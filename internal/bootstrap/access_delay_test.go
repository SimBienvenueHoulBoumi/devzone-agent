package bootstrap

import "testing"

func TestAccessIsRetriedSoonerWhileAServiceStarts(t *testing.T) {
	for failures, want := range map[int]string{0: "1m0s", 1: "10s", accessQuickRetries: "10s", accessQuickRetries + 1: "1m0s"} {
		if got := accessDelay(failures).String(); got != want {
			t.Errorf("after %d failures: %s, want %s", failures, got, want)
		}
	}
}
