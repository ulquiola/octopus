package relay

import (
	"crypto/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNewStoredBodyKeepsSmallRaw(t *testing.T) {
	body := newStoredBody("hello")
	if body.raw != "hello" || body.size != 5 || body.truncated || body.compressed != nil {
		t.Fatalf("body = %+v", body)
	}
}

func TestNewStoredBodyTruncatesUTF8(t *testing.T) {
	raw := strings.Repeat("中", logBodyMaxBytes/3+10)
	body := newStoredBody(raw)
	if body.size != len(raw) || !body.truncated {
		t.Fatalf("size = %d, truncated = %v", body.size, body.truncated)
	}
	if len(body.raw) > logBodyMaxBytes {
		t.Fatalf("stored %d bytes, want <= %d", len(body.raw), logBodyMaxBytes)
	}
	if !utf8.ValidString(body.raw) {
		t.Fatal("truncated body is not valid UTF-8")
	}
}

func TestCompactStoredBodyCompresses(t *testing.T) {
	raw := strings.Repeat("a", 1<<20)
	body := compactStoredBody(newStoredBody(raw))
	if body.raw != "" || len(body.compressed) == 0 {
		t.Fatalf("body was not compressed: raw=%d compressed=%d", len(body.raw), len(body.compressed))
	}
	if body.truncated || body.size != len(raw) {
		t.Fatalf("size = %d, truncated = %v", body.size, body.truncated)
	}
	if got := decodeStoredBody(body); got != raw {
		t.Fatalf("decoded length = %d, want %d", len(got), len(raw))
	}
}

func TestCompactStoredBodyFallsBackForIncompressible(t *testing.T) {
	raw := make([]byte, 2<<20)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	body := compactStoredBody(newStoredBody(string(raw)))
	if body.compressed != nil {
		t.Fatal("incompressible body should not be stored compressed")
	}
	if !body.truncated || body.size != len(raw) {
		t.Fatalf("size = %d, truncated = %v", body.size, body.truncated)
	}
	if len(body.raw) > logBodyFallbackBytes {
		t.Fatalf("fallback kept %d bytes, want <= %d", len(body.raw), logBodyFallbackBytes)
	}
}

func TestCompactStoredBodyKeepsRawWhenCompressionDoesNotHelp(t *testing.T) {
	raw := make([]byte, 70*1024)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	body := compactStoredBody(newStoredBody(string(raw)))
	if body.raw != string(raw) || body.compressed != nil {
		t.Fatalf("body should stay raw: raw=%d compressed=%d", len(body.raw), len(body.compressed))
	}
}

func TestDecodeStoredBodyRejectsCorruptGzip(t *testing.T) {
	if got := decodeStoredBody(storedBody{compressed: []byte("not-gzip")}); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}
