package releaseage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// maxBodyBytes caps one response. The largest this reads is an npm package
// document, vite's at around 40 MB decoded, and the cap keeps a hostile
// answer from filling memory.
const maxBodyBytes = 128 << 20

// open sends one GET and returns the body of a 200, with the time the server
// says it answered. A 404 or 410 comes back as errNotFound, which the proxy
// answers for a version it has no record of.
func open(ctx context.Context, cfg *Config, target string) (io.ReadCloser, time.Time, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("build a request for %s: %w", target, err)
	}

	request.Header.Set("Accept", "application/json")

	response, err := cfg.httpClient().Do(request)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: fetch %s: %w", errTransient, target, err)
	}

	switch {
	case response.StatusCode == http.StatusOK:
		return response.Body, answeredAt(response.Header), nil
	case response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone:
		_ = response.Body.Close()

		return nil, time.Time{}, fmt.Errorf("%w: %s", errNotFound, target)
	case response.StatusCode >= http.StatusInternalServerError:
		_ = response.Body.Close()

		return nil, time.Time{}, fmt.Errorf("%w: %w: %s answered HTTP %d",
			ErrBadStatus, errTransient, target, response.StatusCode)
	default:
		_ = response.Body.Close()

		return nil, time.Time{}, fmt.Errorf("%w: %s answered HTTP %d", ErrBadStatus, target, response.StatusCode)
	}
}

// answeredAt reads a response's Date header, the server's clock rather than
// this host's, and falls back on the local clock when it is missing or does
// not parse.
func answeredAt(header http.Header) time.Time {
	if answered, err := http.ParseTime(header.Get("Date")); err == nil {
		return answered
	}

	return time.Now()
}

// decode fetches one JSON document into into, and returns the time the server
// answered.
func decode(ctx context.Context, cfg *Config, target string, into any) (time.Time, error) {
	body, answered, err := open(ctx, cfg, target)
	if err != nil {
		return time.Time{}, err
	}

	defer func() { _ = body.Close() }()

	if err := json.NewDecoder(io.LimitReader(body, maxBodyBytes)).Decode(into); err != nil {
		return time.Time{}, fmt.Errorf("parse %s: %w", target, err)
	}

	return answered, nil
}
