package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ResumeMetadataStore reads only the fields required to validate a resume.
// Stores without this capability cannot be used for automatic program resume.
type ResumeMetadataStore interface {
	ResumeMetadata(ctx context.Context, id string) (*Session, error)
}

func (s *InMemorySessionStore) ResumeMetadata(ctx context.Context, id string) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	return &Session{
		ID:            sess.ID,
		WorkingDir:    sess.WorkingDir,
		SafetyPolicy:  sess.GetSafetyPolicy(),
		ToolsApproved: sess.GetSafetyPolicy() == SafetyPolicyAutonomous,
		Permissions:   sess.ClonePermissions(),
	}, nil
}

func (s *SQLiteSessionStore) ResumeMetadata(ctx context.Context, id string) (*Session, error) {
	if id == "" {
		return nil, ErrEmptyID
	}
	var sess Session
	var dir, policy, permissions sql.NullString
	err := s.db.QueryRowContext(
		ctx,
		`SELECT id, working_dir, safety_policy, tools_approved, permissions FROM sessions WHERE id = ?`,
		id,
	).Scan(&sess.ID, &dir, &policy, &sess.ToolsApproved, &permissions)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sess.WorkingDir, sess.SafetyPolicy = dir.String, SafetyPolicy(policy.String)
	if permissions.Valid && permissions.String != "" {
		sess.Permissions = &PermissionsConfig{}
		if err := json.Unmarshal([]byte(permissions.String), sess.Permissions); err != nil {
			return nil, fmt.Errorf("invalid session permissions: %w", err)
		}
	}
	return &sess, nil
}
