package platform

import (
	"cmp"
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

// Getenv reads CREW_<k>, or VECHE_<k>, as Crew was named before: a service,
// a hook or a hand that still says the old name keeps working.
func Getenv(k string) string { return cmp.Or(os.Getenv("CREW_"+k), os.Getenv("VECHE_"+k)) }

func Home() string {
	if d := Getenv("HOME"); d != "" {
		return d
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ".crew"
	}
	// Data kept from before the new name stays where it was until it is moved.
	if _, err := os.Stat(filepath.Join(h, ".crew")); err != nil {
		if _, err := os.Stat(filepath.Join(h, ".veche")); err == nil {
			return filepath.Join(h, ".veche")
		}
	}
	return filepath.Join(h, ".crew")
}
