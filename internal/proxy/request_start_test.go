package proxy

import "testing"

func TestRequestStartTimeoutAdaptsOnlyForLargeRequests(t *testing.T) {
	for _, tc := range []struct {
		name         string
		configured   int
		responseBase int
		requestBytes int64
		want         int
	}{
		{"small prompt", 10, 20, 32 << 10, 10},
		{"medium history", 10, 20, 500 << 10, 54},
		{"large agent history", 10, 20, 4_593_039, 120},
		{"operator chooses longer cap", 150, 20, 500 << 10, 150},
		{"disabled overall cap", 0, 20, 4_593_039, 0},
		{"legacy negative value", -1, 20, 4_593_039, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := requestStartTimeoutSeconds(tc.configured, tc.responseBase, tc.requestBytes)
			if got != tc.want {
				t.Fatalf("timeout = %d seconds, want %d", got, tc.want)
			}
		})
	}
}
