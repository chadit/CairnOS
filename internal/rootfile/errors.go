package rootfile

import "errors"

var (
	// ErrNotRegular refuses a file that is not a regular file, a link where
	// links are not followed, or a name that turned into a different file
	// between the check and the open.
	ErrNotRegular = errors.New("not a regular file")

	// ErrEscapes refuses a path that leads out of the directory a read is
	// confined to, which is a link with an absolute target or one that climbs
	// out.
	ErrEscapes = errors.New("a link is followed only when it is relative and stays in its directory")

	// ErrNotDirectory refuses a directory path that names something else, such
	// as a FIFO, before opening it as a root could hang.
	ErrNotDirectory = errors.New("not a directory")
)
