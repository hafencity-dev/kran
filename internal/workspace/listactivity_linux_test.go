package workspace

import (
	"os"
	"testing"
)

func TestProcActivityReadsAProcess(t *testing.T) {
	if n, ok := procActivity(os.Getpid()); !ok || n == 0 {
		t.Fatalf("this process: %d, %v", n, ok)
	}
	if _, ok := procActivity(1 << 30); ok {
		t.Fatal("a process that does not exist was read")
	}
}
