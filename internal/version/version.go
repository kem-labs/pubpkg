// Package version reports what build of pubpkg is running.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// These are set at release time with -ldflags "-X ...". Version is also the
// version of the source: a build without those flags reports it.
var (
	Version = "1.0.0"
	Commit  = ""
	Date    = ""
)

// String returns a one-line description of the build.
func String() string {
	commit, date := Commit, Date
	if commit == "" {
		// A plain "go build" from a checkout still records the revision.
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					commit = s.Value
				case "vcs.time":
					date = s.Value
				}
			}
		}
	}
	out := "pubpkg " + Version
	if commit != "" {
		if len(commit) > 12 {
			commit = commit[:12]
		}
		out += " (" + commit
		if date != "" {
			out += ", " + date
		}
		out += ")"
	}
	return fmt.Sprintf("%s %s %s/%s", out, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
