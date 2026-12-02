package main

import "testing"

func TestShouldRemoveDir(t *testing.T) {
	tests := []struct {
		name    string
		created bool
		keep    bool
		want    bool
	}{
		{"temporary directory", true, false, true},
		{"temporary directory with -keep", true, true, false},
		{"operator -dir", false, false, false},
		{"operator -dir with -keep", false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldRemoveDir(tt.created, tt.keep); got != tt.want {
				t.Errorf("shouldRemoveDir(%v, %v) = %v, want %v", tt.created, tt.keep, got, tt.want)
			}
		})
	}
}
