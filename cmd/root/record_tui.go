package root

import (
	"context"
	"log/slog"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/tui/recorder"
)

// recordTUITest wraps the live model and returns a finalizer to call after the TUI stops.
func recordTUITest(ctx context.Context, out *cli.Printer, cassettePath, agentFile string) (wrap func(tea.Model) tea.Model, finish func()) {
	var rec *recorder.Recorder
	wrap = func(model tea.Model) tea.Model {
		rec = recorder.New(model)
		return rec
	}
	finish = func() {
		if rec == nil || !rec.HasInput() {
			return
		}
		path, err := rec.WriteTest(recorder.GenerateOptions{
			AgentFile:    agentFile,
			CassettePath: cassettePath,
		})
		if err != nil {
			slog.ErrorContext(ctx, "Failed to write generated TUI test", "error", err)
			return
		}
		out.Println("Generated TUI test: " + path + " (see its header comment to make it runnable)")
	}
	return wrap, finish
}
