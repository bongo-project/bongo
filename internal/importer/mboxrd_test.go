package importer

import "testing"

func TestMboxUnescape(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain text", "hello", "hello"},
		{"empty", "", ""},
		{"escaped from", ">From you", "From you"},
		{"doubly escaped", ">>From you", ">From you"},
		{"triply escaped", ">>>From you", ">>From you"},
		{"header untouched", "From: a@example.com", "From: a@example.com"},
		{"quoted header untouched", ">From: a@example.com", ">From: a@example.com"},
		{"no space after from", ">Fromage", ">Fromage"},
		{"quote not from", "> quoted", "> quoted"},
		{"lowercase from", ">from you", ">from you"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mboxUnescape(tt.in); got != tt.want {
				t.Errorf("mboxUnescape(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
