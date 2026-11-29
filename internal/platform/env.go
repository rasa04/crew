package platform

import (
	"os"
	"path/filepath"
	"runtime/debug"
)

// Version: the module's as go install stamps it, or the commit a local build
// was made from.
func Version() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Version
	}
	return "devel"
}

// Getenv reads CREW_<k>.
func Getenv(k string) string { return os.Getenv("CREW_" + k) }

func Home() string {
	if d := Getenv("HOME"); d != "" {
		return d
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ".crew"
	}
	return filepath.Join(h, ".crew")
}
