package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetCorePathAndStartWithPortsFallback(t *testing.T) {
	eng := New("127.0.0.1:0", "secret")
	dir := t.TempDir()
	eng.SetDataDir(dir)

	// Empty SetCorePath must not overwrite; StartWithPorts should fall back to <dataDir>/core/<coreFileName()>
	eng.SetCorePath("")
	if got := eng.Status().CorePath; got != "" {
		t.Fatalf("expected empty CorePath, got %q", got)
	}

	err := eng.StartWithPorts(context.Background(), []byte("mixed-port: 0\n"), "127.0.0.1", 0, 0)
	if err == nil {
		t.Fatalf("expected error when fallback core binary does not exist")
	}
	wantFallback := filepath.Join(dir, "core", coreFileName())
	if !strings.Contains(err.Error(), wantFallback) {
		t.Fatalf("expected error to reference fallback path %q, got %v", wantFallback, err)
	}

	customPath := filepath.Join(dir, "custom", "mihomo-bin")
	eng.SetCorePath(customPath)
	if got := eng.Status().CorePath; got != customPath {
		t.Fatalf("CorePath = %q, want %q", got, customPath)
	}
	// Setting empty string later must not clear existing corePath
	eng.SetCorePath("")
	if got := eng.Status().CorePath; got != customPath {
		t.Fatalf("CorePath cleared by empty SetCorePath: got %q, want %q", got, customPath)
	}
}
