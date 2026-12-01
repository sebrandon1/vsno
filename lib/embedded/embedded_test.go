package embedded

import (
	"testing"
	"testing/fstest"
)

func TestRead(t *testing.T) {
	fsys := fstest.MapFS{
		"scripts/run.sh": {Data: []byte("echo hi\n")},
	}
	if got := Read(fsys, "scripts/run.sh"); got != "echo hi\n" {
		t.Errorf("Read = %q, want the embedded bytes", got)
	}
}

func TestReadPanicsWhenMissing(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Read of a missing asset did not panic")
		}
	}()
	Read(fstest.MapFS{}, "scripts/missing.sh")
}
