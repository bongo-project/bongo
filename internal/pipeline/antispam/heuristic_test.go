package antispam

import (
	"context"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/antispam"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const heuristicTestMessage = "From: promo@bulk.example\r\nTo: bob@example.com\r\nSubject: FREE MONEY!!! CLICK NOW\r\n" +
	"Message-ID: <h-1@bulk.example>\r\nContent-Type: text/plain\r\n\r\n" +
	"Congratulations winner! Claim your free prize now. Click here to buy cheap viagra, 100% guaranteed.\r\n"

func scoreOf(t *testing.T, opts ...Option) (float32, []string) {
	t.Helper()
	p := NewBuiltinProcessor(antispam.NewScorer(), opts...)
	env := &bongov1.QueueEnvelope{Sender: "promo@bulk.example", Recipients: []string{"bob@example.com"}}
	res, err := p.Process(context.Background(), env, strings.NewReader(heuristicTestMessage))
	if err != nil {
		t.Fatal(err)
	}
	return res.Score, res.Reasons
}

func TestWithHeuristicScoring(t *testing.T) {
	on, onReasons := scoreOf(t)
	if on <= 0 || len(onReasons) == 0 {
		t.Fatalf("scorer on: score %v reasons %v, want a positive score", on, onReasons)
	}
	if got, _ := scoreOf(t, WithHeuristicScoring(true)); got != on {
		t.Errorf("explicit on = %v, want the default %v", got, on)
	}
	off, offReasons := scoreOf(t, WithHeuristicScoring(false))
	if off != 0 || len(offReasons) != 0 {
		t.Errorf("scorer off: score %v reasons %v, want nothing counted", off, offReasons)
	}
}
