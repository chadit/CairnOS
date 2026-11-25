package main

import "errors"

// errUsage reports a command line this tool does not understand.
var errUsage = errors.New("usage: releaseage plan -cutoff <time> -go <go line> | " +
	"npm -cutoff <time> <package.json> | check -cutoff <time> <before> <after>")
