package main

import (
	"testing"
	"time"
)

func TestBusyComesAndGoes(t *testing.T) {
	var b busyMap
	b.set("a", time.Minute)
	b.set("b", time.Minute)
	b.set("b", 0)
	b.set("c", -time.Second)
	got := b.list()
	if _, ok := got["a"]; !ok || len(got) != 1 {
		t.Fatalf("busy = %v, want only a", got)
	}
	b.until["a"] = time.Now().Add(-time.Second).UnixMilli()
	if got := b.list(); len(got) != 0 {
		t.Fatalf("expired busy still listed: %v", got)
	}
}
