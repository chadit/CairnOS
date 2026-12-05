package vault

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/chadit/CairnOS/internal/store"
)

// Query runs the typed graph query against Postgres, behaviorally identical to
// the sqlite backend; the shared conformance suite runs both through one spec
// so a divergence fails a test. Semantic falls back to keyword with
// QueryResult.Fallback set.
func (s *Postgres) Query(ctx context.Context, query *Query) (QueryResult, error) {
	result := QueryResult{Fallback: query.Semantic}
	workspace := store.WorkspaceFromContext(ctx)

	scope, err := s.candidateIDs(ctx, query, workspace)
	if err != nil {
		return QueryResult{}, err
	}

	if scope.bounded && len(scope.ids) == 0 {
		return result, nil
	}

	docs, err := s.filterDocuments(ctx, query, workspace, scope)
	if err != nil {
		return QueryResult{}, err
	}

	result.Documents = docs

	return result, nil
}

// candidateIDs returns the scope the link traversal restricts the query to.
// Mirrors the sqlite backend.
func (s *Postgres) candidateIDs(ctx context.Context, query *Query, workspace string) (linkScope, error) {
	if query.LinkedFrom == "" {
		return linkScope{}, nil
	}

	reached, err := s.traverseLinks(ctx, query.LinkedFrom, clampHops(query.Hops), workspace)
	if err != nil {
		return linkScope{}, err
	}

	return linkScope{ids: reached, bounded: true}, nil
}

// traverseLinks runs the same bounded BFS the sqlite backend runs, one query
// per hop over the links table, excluding the source and guarding cycles.
func (s *Postgres) traverseLinks(ctx context.Context, source string, hops int, workspace string) ([]string, error) {
	visited := map[string]struct{}{source: {}}
	frontier := []string{source}

	var reached []string

	for remaining := hops; remaining > 0 && len(frontier) > 0; remaining-- {
		next, err := s.linkTargetsFor(ctx, frontier, workspace)
		if err != nil {
			return nil, err
		}

		frontier = frontier[:0]

		for _, target := range next {
			if _, seen := visited[target]; seen {
				continue
			}

			visited[target] = struct{}{}
			reached = append(reached, target)
			frontier = append(frontier, target)
		}
	}

	slices.Sort(reached)

	return reached, nil
}

// linkTargetsFor reads every outbound target of the given source ids in one
// query, the per-level BFS expansion. The sources travel as one text array, so
// the query binds two parameters however wide the level is.
func (s *Postgres) linkTargetsFor(ctx context.Context, sources []string, workspace string) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT DISTINCT target_id FROM document_links WHERE doc_id = ANY($1::text[]) AND workspace_id = $2",
		sources, workspace)
	if err != nil {
		return nil, fmt.Errorf("traverse links: %w", err)
	}
	defer rows.Close()

	return collectPGIDs(rows)
}

// filterDocuments applies the tag, project, and text filters over the
// candidate set (or the whole workspace), returning matching documents. A
// running parameter index keeps the numbered placeholders in step with args.
func (s *Postgres) filterDocuments(ctx context.Context, query *Query, workspace string, scope linkScope) ([]Document, error) {
	next := 1
	where := []string{"workspace_id = $" + strconv.Itoa(next)}
	args := []any{workspace}
	next++

	// The scope travels as one text array, so it binds one parameter however
	// many documents the traversal reached.
	if scope.bounded {
		where = append(where, "id = ANY($"+strconv.Itoa(next)+"::text[])")
		args = append(args, scope.ids)
		next++
	}

	for _, tag := range queryTags(query) {
		where = append(where,
			"EXISTS (SELECT 1 FROM jsonb_array_elements_text(documents.tags_json) AS t(value) WHERE value = $"+
				strconv.Itoa(next)+")")
		args = append(args, tag)
		next++
	}

	if trimmed := strings.TrimSpace(query.Text); trimmed != "" {
		where = append(where,
			"to_tsvector('simple', title || ' ' || body) @@ plainto_tsquery('simple', $"+strconv.Itoa(next)+")")
		args = append(args, trimmed)
		next++
	}

	limitPlaceholder := "$" + strconv.Itoa(next)

	args = append(args, limitOrNull(query.Limit))

	sqlText := "SELECT " + pgDocColumns + " FROM documents WHERE " + strings.Join(where, " AND ") +
		" ORDER BY created_at DESC, id DESC LIMIT " + limitPlaceholder

	return s.runDocumentQuery(ctx, sqlText, args)
}

// runDocumentQuery executes a built document query and collects the rows.
func (s *Postgres) runDocumentQuery(ctx context.Context, sqlText string, args []any) ([]Document, error) {
	rows, err := s.pool.Query(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("query documents: %w", err)
	}
	defer rows.Close()

	docs, err := collectPGDocuments(rows)
	if err != nil {
		return nil, fmt.Errorf("query documents: %w", err)
	}

	return docs, nil
}
