package releaseage

import "time"

// progressInterval is the shortest gap between two progress lines of one
// loop. Reading three days of the module index takes minutes, and a line
// every ten seconds shows the run is moving without burying the lines that
// name a skipped or held version.
const progressInterval = 10 * time.Second

// progress paces the progress lines of one long loop: its first step, then
// at most one per progressInterval, and always its last, so a short loop
// prints its start and end and a long one cannot look frozen.
type progress struct {
	logged time.Time
}

// due reports whether a loop at a step, its last when last is true, should
// log a progress line now, and if so counts the line as logged.
func (p *progress) due(last bool) bool {
	if !last && !p.logged.IsZero() && time.Since(p.logged) < progressInterval {
		return false
	}

	p.logged = time.Now()

	return true
}
