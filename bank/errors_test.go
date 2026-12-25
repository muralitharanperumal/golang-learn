package bank

import "testing"

// A table-driven test: one table of cases, one loop that checks them all.
func TestFormatCents(t *testing.T) {
	tests := []struct {
		name  string
		cents int64
		want  string
	}{
		{name: "zero", cents: 0, want: "0.00"},
		{name: "whole dollars", cents: 1200, want: "12.00"},
		{name: "cents need a leading zero", cents: 105, want: "1.05"},
		{name: "under one dollar", cents: 50, want: "0.50"},
		{name: "negative", cents: -150, want: "-1.50"},
		{name: "negative under one dollar", cents: -50, want: "-0.50"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FormatCents(tt.cents)
			if got != tt.want {
				t.Errorf("FormatCents(%d) = %q, want %q", tt.cents, got, tt.want)
			}
		})
	}
}
