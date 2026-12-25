package store

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

func TestDataModelDocsMatchSchema(t *testing.T) {
	const marker = "<!-- schema-sha256:"
	doc, err := os.ReadFile("../../docs/data-model.md")
	if err != nil {
		t.Fatalf("read data model reference: %v", err)
	}

	docText := string(doc)
	start := strings.Index(docText, marker)
	if start < 0 {
		t.Fatalf("data model reference is missing %q checksum marker", marker)
	}
	start += len(marker)
	end := strings.Index(docText[start:], "-->")
	if end < 0 {
		t.Fatal("data model reference checksum marker is not closed")
	}
	got := strings.TrimSpace(docText[start : start+end])
	want := sha256.Sum256([]byte(schema))
	if got != hex.EncodeToString(want[:]) {
		t.Fatalf("data model reference is out of sync with store schema; update docs/data-model.md and its checksum (want %x)", want)
	}
}
