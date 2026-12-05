package vault

import "errors"

// Sentinel errors for the vault package.
var (
	// ErrDocumentNotFound reports a Get or Delete against an id that has no
	// document, either never put or already deleted.
	ErrDocumentNotFound = errors.New("vault document not found")

	// ErrInvalidText reports a document id or link that is not valid UTF-8. The
	// SQLite link write sends targets as a JSON array, and JSON encoding replaces
	// the bad bytes, so the link would be stored under an id the raw document id
	// never matches. Postgres refuses such text outright; checking first gives
	// both backends one error.
	ErrInvalidText = errors.New("vault document id or link is not valid UTF-8")
)
