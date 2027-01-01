package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pycloux/cbshare/internal/config"
)

func TestShortPasswordRefused(t *testing.T) {
	cfg := config.Default()
	cfg.Database = filepath.Join(t.TempDir(), "cbshare.db")
	for _, pw := range []string{"short", "elevenchars", "ééééééééééé"} { // characters, not bytes
		if _, err := firstStart(t.Context(), cfg, pw); err == nil || !strings.Contains(err.Error(), "at least 12 characters") {
			t.Fatalf("%q: got %v", pw, err)
		}
	}
	if _, err := os.Stat(cfg.Database); !os.IsNotExist(err) {
		t.Fatal("no database may be created")
	}

	st, err := firstStart(t.Context(), cfg, "twelve chars")
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	// With a database in place, that is what the error should be about.
	if _, err := firstStart(t.Context(), cfg, "short"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("existing database: got %v", err)
	}
}
