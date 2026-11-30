package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/chadit/CairnOS/internal/store"
)

// BindMessageThread upserts the root post for one thread key, matching the
// sqlite backend: a root that went missing is replaced in one statement.
func (s *Store) BindMessageThread(ctx context.Context, thread store.MessageThread, rootID string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO message_threads (workspace_id, identity, target, thread_key, root_id, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (workspace_id, identity, target, thread_key) DO UPDATE SET
		     root_id = excluded.root_id,
		     updated_at = excluded.updated_at`,
		store.WorkspaceFromContext(ctx), thread.Identity, thread.Target, thread.Key, rootID, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("bind message thread %s: %w", thread, err)
	}

	return nil
}

// LookupMessageThread reads the root post for one thread key. A key bound in
// another workspace reads as not found, so tenants never reply into each other's threads.
func (s *Store) LookupMessageThread(ctx context.Context, thread store.MessageThread) (string, error) {
	var rootID string

	err := s.pool.QueryRow(ctx,
		`SELECT root_id FROM message_threads
		 WHERE workspace_id = $1 AND identity = $2 AND target = $3 AND thread_key = $4`,
		store.WorkspaceFromContext(ctx), thread.Identity, thread.Target, thread.Key).Scan(&rootID)
	if errors.Is(err, errNoRows) {
		return "", fmt.Errorf("%w: %s", store.ErrMessageThreadNotFound, thread)
	}

	if err != nil {
		return "", fmt.Errorf("lookup message thread %s: %w", thread, err)
	}

	return rootID, nil
}
