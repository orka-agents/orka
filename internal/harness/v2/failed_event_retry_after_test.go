package v2

import "testing"

func TestFailedEventRetryAfterBounds(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		seconds int64
		wantErr bool
	}{
		{"unset", 0, false},
		{"hinted", 60, false},
		{"maximum", MaxFailedRetryAfterSeconds, false},
		{"negative", -1, true},
		{"above maximum", MaxFailedRetryAfterSeconds + 1, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := FailedEvent{Code: "provider_rate_limited", Message: "limited", RetryAfterSeconds: test.seconds}.Validate()
			if (err != nil) != test.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %t", err, test.wantErr)
			}
		})
	}
}
