package bundle

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A file that a killed hauth left half written is not one of the CLI.
func TestTemporaryFilesAreLeftOut(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "tokens", "in"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tokens/a", "tokens/in/b", "tokens/in/.hauth-123"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ExpandGlobs(home, []string{"tokens/**"})
	if want := []string{"tokens/a", "tokens/in/b"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
}
