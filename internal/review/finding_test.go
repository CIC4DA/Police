package review

import "testing"

func TestSeverityValid(t *testing.T) {
	tests := []struct {
		name string
		sev  Severity
		want bool
	}{
		{name: "low", sev: SeverityLow, want: true},
		{name: "medium", sev: SeverityMedium, want: true},
		{name: "high", sev: SeverityHigh, want: true},

		// Things a model might send back. Severity("...") converts a string
		// to a Severity; the conversion always works, which is why Valid
		// exists.
		{name: "empty", sev: Severity(""), want: false},
		{name: "unknown word", sev: Severity("critical"), want: false},
		{name: "wrong case", sev: Severity("High"), want: false},
		{name: "trailing space", sev: Severity("low "), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.sev.Valid(); got != tt.want {
				t.Errorf("Severity(%q).Valid() = %v, want %v", tt.sev, got, tt.want)
			}
		})
	}
}
