package concernpkg

import "testing"

func TestConcernFileHasNoHeaderAtAll(t *testing.T) {
	if 1+1 != 2 {
		t.Fatal("arithmetic broke")
	}
}
