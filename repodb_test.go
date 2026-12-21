package main

import (
	"strings"
	"testing"
)

func TestParseDesc(t *testing.T) {
	hash := strings.Repeat("AB", 32)
	desc := []byte("%FILENAME%\r\n example.pkg.tar.zst \r\n\r\n" +
		"%PGPSIG%\n" + strings.Repeat("A", 70_000) + "\n\n" +
		"%SHA256SUM%\n" + hash + "\n\n%CSIZE%\n123")

	name, info, ok := parseDesc(desc)
	want := FileInfo{Size: 123, SHA256: strings.ToLower(hash)}
	if !ok || name != "example.pkg.tar.zst" || info != want {
		t.Fatalf("parseDesc = (%q, %+v, %t), want (%q, %+v, true)", name, info, ok, "example.pkg.tar.zst", want)
	}
}

func BenchmarkParseDesc(b *testing.B) {
	desc := []byte("%FILENAME%\nexample-1.0-1-x86_64.pkg.tar.zst\n\n%CSIZE%\n123\n\n" +
		"%SHA256SUM%\n" + strings.Repeat("ab", 32) + "\n\n" +
		"%PGPSIG%\n" + strings.Repeat("A", 512) + "\n\n%DEPENDS%\nglibc\ngcc-libs\n")
	for b.Loop() {
		parseDesc(desc)
	}
}
