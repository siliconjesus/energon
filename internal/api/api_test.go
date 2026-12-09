package api

import "testing"

func TestValidImage(t *testing.T) {
	for _, ok := range []string{"alpine", "docker.io/library/alpine:3.20", "localhost/energon-imagegen:latest", "quay.io/x/y@sha256:abc"} {
		if !ValidImage(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "--privileged", "-v", "--volume=/:/host", "alpine --privileged", "alpine\n", "a\tb"} {
		if ValidImage(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
