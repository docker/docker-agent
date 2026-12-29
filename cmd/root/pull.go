package root

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/docker/docker-agent/pkg/atomicfile"
	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/content"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/protect"
	"github.com/docker/docker-agent/pkg/remote"
	"github.com/docker/docker-agent/pkg/telemetry"
)

type pullFlags struct {
	force bool
	key   string
}

func newPullCmd() *cobra.Command {
	var flags pullFlags

	cmd := &cobra.Command{
		Use:   "pull <registry-ref>",
		Short: "Pull an agent from an OCI registry",
		Long: `Pull an agent configuration file from an OCI registry.

With --key, the pulled agent YAML is verified against the protection recorded
by 'share push --key': a signature is checked with the same secret or the
matching public key; an encrypted copy (push --encrypt) is decrypted with the
same secret or the matching private key and compared to the YAML. The key is
given inline, or as a path prefixed with file:// (e.g. --key file://~/.ssh/id_ed25519.pub).
With an asymmetric key the artifact must carry a signature. The pull fails if
the artifact is unprotected or the check does not pass.`,
		Args: cobra.ExactArgs(1),
		RunE: flags.runPullCommand,
	}

	cmd.PersistentFlags().BoolVar(&flags.force, "force", false, "Force pull even if the configuration already exists locally")
	cmd.Flags().StringVar(&flags.key, "key", "", "Key used to verify the agent: PEM/OpenSSH key or symmetric secret, inline or as file://<path> (or set "+envEncryptKey+")")

	return cmd
}

func (f *pullFlags) runPullCommand(cmd *cobra.Command, args []string) (commandErr error) {
	ctx := cmd.Context()
	telemetry.TrackCommand(ctx, "share", append([]string{"pull"}, args...))
	defer func() { // do not inline this defer so that commandErr is not resolved early
		telemetry.TrackCommandError(ctx, "share", append([]string{"pull"}, args...), commandErr)
	}()

	out := cli.NewPrinter(cmd.OutOrStdout())
	registryRef := args[0]
	slog.DebugContext(ctx, "Starting pull", "registry_ref", registryRef)

	key, err := resolveKey(f.key)
	if err != nil {
		return err
	}

	out.Println("Pulling agent", registryRef)

	_, err = remote.Pull(ctx, registryRef, f.force)
	if err != nil {
		return fmt.Errorf("failed to pull artifact: %w", err)
	}

	store, err := content.NewStore()
	if err != nil {
		return fmt.Errorf("failed to open content store: %w", err)
	}
	storeKey, err := remote.FullyQualifiedReference(registryRef)
	if err != nil {
		return fmt.Errorf("failed to normalize registry reference: %w", err)
	}
	yamlFile, err := store.GetArtifact(storeKey)
	if err != nil {
		return fmt.Errorf("failed to get agent yaml: %w", err)
	}

	if key != nil {
		metadata, err := store.GetArtifactMetadata(storeKey)
		if err != nil {
			return fmt.Errorf("failed to get artifact metadata: %w", err)
		}
		verified, err := key.VerifyAnnotations(metadata.Annotations, []byte(yamlFile))
		if err != nil {
			return fmt.Errorf("verifying %s: %w", registryRef, err)
		}
		// The signature proves who published the YAML, not where it was read
		// from: check the attested subject against the reference we asked for,
		// so a signed artifact copied elsewhere is rejected.
		if err := verified.CheckSubject(registryRef); err != nil {
			return fmt.Errorf("verifying %s: %w", registryRef, err)
		}
		out.Printf("Verified %s\n", verified.SignatureAlgorithmSummary())
		printAttestation(out, verified.Statement)
	}

	// Windows does not allow ":" in a file name.
	fileName := strings.NewReplacer("/", "_", ":", "@").Replace(registryRef) + ".yaml"
	absPath, err := filepath.Abs(fileName)
	if err != nil {
		return err
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(absPath)); err == nil {
		absPath = filepath.Join(dir, fileName)
	}
	// The checksum of the last version pulled to this file tells whether it was edited.
	record := filepath.Join(paths.GetDataDir(), "pulled", checksum(absPath))
	info, err := os.Lstat(fileName)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		err = createFile(fileName, yamlFile)
	case err != nil:
	case !info.Mode().IsRegular():
		err = fmt.Errorf("%s is not a regular file", fileName)
	default:
		if !f.force {
			err = checkUnedited(fileName, yamlFile, record)
		}
		if err == nil {
			err = atomicfile.Write(fileName, strings.NewReader(yamlFile), info.Mode().Perm())
		}
	}
	if err != nil {
		return err
	}

	out.Printf("Agent saved to %s\n", fileName)

	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		return err
	}
	return os.WriteFile(record, []byte(checksum(yamlFile)), 0o600)
}

// createFile fails when the name is taken, even by a link to a missing file.
func createFile(name, yaml string) error {
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // pulled agent yaml is meant to be readable
	if err != nil {
		return err
	}
	_, err = file.WriteString(yaml)
	return errors.Join(err, file.Close())
}

// checkUnedited fails when the file is neither the new version nor the last one pulled.
func checkUnedited(name, newContent, record string) error {
	local, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	pulled, _ := os.ReadFile(record)
	if string(local) != newContent && checksum(string(local)) != string(pulled) {
		return fmt.Errorf("%s has local changes, use --force to overwrite it", name)
	}
	return nil
}

func checksum(s string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))
}

// printAttestation reports the authenticated metadata of a verified artifact.
// A predicate this version does not know is reported as such rather than
// hidden: the signature is still valid, only the metadata is opaque.
func printAttestation(out *cli.Printer, stmt protect.Statement) {
	if stmt.SubjectName() == "" {
		return
	}
	out.Printf("  image:   %s\n", stmt.SubjectName())
	out.Printf("  digest:  %s\n", stmt.Digest())
	if !stmt.PredicateUnderstood {
		out.Printf("  note:    predicate %s not understood by this version\n", stmt.PredicateType)
		return
	}
	if created := stmt.Predicate.Created; created != "" {
		out.Printf("  created: %s\n", created)
	}
	for _, field := range slices.Sorted(maps.Keys(stmt.Predicate.Unknown)) {
		out.Printf("  %s: %s\n", field, stmt.Predicate.Unknown[field])
	}
}
