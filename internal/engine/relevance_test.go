package engine

import (
	"strings"
	"testing"
)

func TestNormalizeQuery(t *testing.T) {
	if got, want := NormalizeQuery("  ubuntu\u3000 24.04 \t "), "ubuntu 24.04"; got != want {
		t.Fatalf("NormalizeQuery = %q, want %q", got, want)
	}
	if got, want := NormalizeQuery("ＵＢＵＮＴＵ　２４．０４\u200b"), "UBUNTU 24.04"; got != want {
		t.Fatalf("NormalizeQuery full-width = %q, want %q", got, want)
	}
}

func TestRankResultsPrefersExactAndAllTokens(t *testing.T) {
	results := []Result{
		{FileName: "other-ubuntu-only.iso"},
		{FileName: "ubuntu-24.04-desktop-amd64.iso"},
		{FileName: "ubuntu-24.04.iso"},
		{FileName: "nothing.iso"},
	}
	got := rankResults("ubuntu 24.04", results)
	if len(got) != len(results) {
		t.Fatalf("rank returned %d results, want %d", len(got), len(results))
	}
	// Exact base name match must lead, then phrase match, then partial, then none.
	if got[0].FileName != "ubuntu-24.04.iso" {
		t.Fatalf("first = %q, want exact match ubuntu-24.04.iso", got[0].FileName)
	}
	if !strings.Contains(got[1].FileName, "ubuntu-24.04-desktop") {
		t.Fatalf("second = %q, want phrase match", got[1].FileName)
	}
	if got[3].FileName != "nothing.iso" {
		t.Fatalf("last = %q, want unrelated result", got[3].FileName)
	}
}

func TestFilterStrictKeepsAllTokensAndFallsBack(t *testing.T) {
	results := []Result{
		{FileName: "ubuntu-only.iso"},
		{FileName: "ubuntu-24.04.iso"},
	}
	got := filterStrict("ubuntu 24.04", results)
	if len(got) != 1 || got[0].FileName != "ubuntu-24.04.iso" {
		t.Fatalf("strict result = %+v", got)
	}
	// No result contains all tokens -> fallback to the original list.
	fallback := filterStrict("ubuntu missingtoken", results)
	if len(fallback) != len(results) {
		t.Fatalf("fallback len = %d, want %d", len(fallback), len(results))
	}
}

func TestDeriveExtensionAndFileType(t *testing.T) {
	if got := deriveExtension("Ubuntu.24.04.iso"); got != "iso" {
		t.Fatalf("deriveExtension = %q, want iso", got)
	}
	if got := deriveFileType("mkv"); got != "Video" {
		t.Fatalf("deriveFileType(mkv) = %q, want Video", got)
	}
	if got := normalizeExtension(".PDF"); got != "pdf" {
		t.Fatalf("normalizeExtension(.PDF) = %q, want pdf", got)
	}
}

func TestBetterResultFileName(t *testing.T) {
	if got := betterResultFileName("", "a.mkv"); got != "a.mkv" {
		t.Fatalf("empty name = %q", got)
	}
	if got := betterResultFileName("short.mkv", "short-1080p-x264.mkv"); got != "short-1080p-x264.mkv" {
		t.Fatalf("longer name = %q", got)
	}
	if got := betterResultFileName("noext", "noext.mkv"); got != "noext.mkv" {
		t.Fatalf("name with extension = %q", got)
	}
}
