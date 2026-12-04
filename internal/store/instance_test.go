package store

import (
	"context"
	"path/filepath"
	"testing"
)

// A database keeps its instance for as long as the file exists, a new file gets another, and a reader sees
// the one a server assigned. A client compares two of these to tell a server that removed a session from
// one whose database was replaced, so either half going wrong turns one case into the other.
func TestInstanceIdentifiesTheDatabaseFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "cm.db")

	open := func(p string) string {
		t.Helper()
		s, err := Open(ctx, p)
		if err != nil {
			t.Fatalf("Open(%s) error = %v", p, err)
		}
		defer s.Close()
		return s.Instance()
	}

	first := open(path)
	if first == "" {
		t.Fatal("Instance() is empty for a database a server opened")
	}
	again := open(path)

	reader, err := OpenExisting(ctx, path)
	if err != nil {
		t.Fatalf("OpenExisting() error = %v", err)
	}
	read := reader.Instance()
	reader.Close()

	replaced := open(filepath.Join(dir, "replaced.db"))

	got := [3]string{again, read, replaced}
	want := [3]string{first, first, replaced}
	if got != want || replaced == first {
		t.Errorf("instances (reopened, read, new file) = %v, want %v with the new file's differing from %s",
			got, want, first)
	}
}
