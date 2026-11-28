package journal

import (
	"errors"
	"reflect"
	"testing"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func settingsOf(m map[string]*bongov1.JournalSetting) func(string) (*bongov1.JournalSetting, error) {
	return func(d string) (*bongov1.JournalSetting, error) { return m[d], nil }
}

func TestPlan(t *testing.T) {
	localA := &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	extB := &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}
	alice := Identity{UserID: "alice", Domain: "a.example"}
	bobA := Rcpt{Address: "bob@a.example", UserID: "bob", Domain: "a.example"}
	carolB := Rcpt{Address: "carol@b.example", UserID: "carol", Domain: "b.example"}
	ext := Rcpt{Address: "x@outside.example"}

	type want struct {
		domain string
		rcpts  []string
		dir    string
	}
	tests := []struct {
		name     string
		sender   Identity
		rcpts    []Rcpt
		settings map[string]*bongov1.JournalSetting
		want     []want
	}{
		{
			name:     "inbound to one domain",
			rcpts:    []Rcpt{bobA, ext},
			settings: map[string]*bongov1.JournalSetting{"a.example": localA},
			want:     []want{{"a.example", []string{"bob@a.example"}, DirectionInbound}},
		},
		{
			name:  "two domains list only their own recipients",
			rcpts: []Rcpt{bobA, carolB},
			settings: map[string]*bongov1.JournalSetting{
				"a.example": localA, "b.example": extB,
			},
			want: []want{
				{"a.example", []string{"bob@a.example"}, DirectionInbound},
				{"b.example", []string{"carol@b.example"}, DirectionInbound},
			},
		},
		{
			name:     "outbound lists every recipient including bcc",
			sender:   alice,
			rcpts:    []Rcpt{ext, {Address: "bcc@secret.example"}, carolB},
			settings: map[string]*bongov1.JournalSetting{"a.example": localA, "b.example": extB},
			want: []want{
				{"a.example", []string{"x@outside.example", "bcc@secret.example", "carol@b.example"}, DirectionOutbound},
				{"b.example", []string{"carol@b.example"}, DirectionInbound},
			},
		},
		{
			name:     "within the domain gives exactly one report",
			sender:   alice,
			rcpts:    []Rcpt{bobA},
			settings: map[string]*bongov1.JournalSetting{"a.example": localA},
			want:     []want{{"a.example", []string{"bob@a.example"}, DirectionInternal}},
		},
		{
			name:     "journal account as sender is skipped",
			sender:   Identity{UserID: "jA", Domain: "a.example"},
			rcpts:    []Rcpt{bobA, ext},
			settings: map[string]*bongov1.JournalSetting{"a.example": localA},
		},
		{
			name:     "journal account as recipient is dropped",
			rcpts:    []Rcpt{bobA, {Address: "journal@a.example", UserID: "jA", Domain: "a.example"}},
			want:     []want{{"a.example", []string{"bob@a.example"}, DirectionInbound}},
			settings: map[string]*bongov1.JournalSetting{"a.example": localA},
		},
		{
			name:     "only the journal account as recipient gives nothing",
			sender:   alice,
			rcpts:    []Rcpt{{Address: "journal@a.example", UserID: "jA", Domain: "a.example"}},
			settings: map[string]*bongov1.JournalSetting{"a.example": localA},
		},
		{
			name:     "an external journal address as recipient is dropped",
			sender:   alice,
			rcpts:    []Rcpt{{Address: "Archive@Vendor.example"}, ext},
			settings: map[string]*bongov1.JournalSetting{"a.example": {Enabled: true, Address: "archive@vendor.example"}},
			want:     []want{{"a.example", []string{"x@outside.example"}, DirectionOutbound}},
		},
		{
			name:     "a disabled setting does nothing",
			sender:   alice,
			rcpts:    []Rcpt{bobA},
			settings: map[string]*bongov1.JournalSetting{"a.example": {Enabled: false, Address: "journal@a.example", UserId: "jA"}},
		},
		{
			name:     "no setting does nothing",
			sender:   alice,
			rcpts:    []Rcpt{bobA},
			settings: map[string]*bongov1.JournalSetting{},
		},
		{
			name:     "an alias-domain address is a user of the primary domain",
			rcpts:    []Rcpt{{Address: "bob@alias.example", UserID: "bob", Domain: "a.example"}},
			settings: map[string]*bongov1.JournalSetting{"a.example": localA},
			want:     []want{{"a.example", []string{"bob@alias.example"}, DirectionInbound}},
		},
		{
			name:     "duplicate recipients are listed once",
			rcpts:    []Rcpt{bobA, {Address: "BOB@a.example", UserID: "bob", Domain: "a.example"}},
			settings: map[string]*bongov1.JournalSetting{"a.example": localA},
			want:     []want{{"a.example", []string{"bob@a.example"}, DirectionInbound}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Plan(tc.sender, tc.rcpts, settingsOf(tc.settings))
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			var gotW []want
			for _, r := range got {
				gotW = append(gotW, want{r.Domain, r.Recipients, r.Direction})
			}
			if !reflect.DeepEqual(gotW, tc.want) {
				t.Fatalf("reports = %+v, want %+v", gotW, tc.want)
			}
		})
	}
}

// The plan takes the sender from the authenticated identity only. A message
// that carries the journal address as its envelope sender has no field to
// carry it in, so a forged MAIL FROM cannot avoid a report.
func TestPlanForgedEnvelopeSenderStillJournaled(t *testing.T) {
	set := &bongov1.JournalSetting{Enabled: true, Address: "journal@a.example", UserId: "jA"}
	rcpts := []Rcpt{{Address: "bob@a.example", UserID: "bob", Domain: "a.example"}}
	got, err := Plan(Identity{}, rcpts, settingsOf(map[string]*bongov1.JournalSetting{"a.example": set}))
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v; want one report", got, err)
	}
}

func TestPlanSettingsError(t *testing.T) {
	boom := errors.New("boom")
	_, err := Plan(Identity{UserID: "u", Domain: "a.example"}, []Rcpt{{Address: "x@y.example"}},
		func(string) (*bongov1.JournalSetting, error) { return nil, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
}
