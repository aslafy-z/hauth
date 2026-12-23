package common

import (
	"context"
	"testing"
)

func TestExecRunnerCapsOutput(t *testing.T) {
	out, _, code, err := ExecRunner(context.Background(), "head", "-c", "20000000", "/dev/zero")
	if err != nil || code != 0 || len(out) != maxOutput {
		t.Fatalf("%d bytes, exit %d, %v", len(out), code, err)
	}
}
