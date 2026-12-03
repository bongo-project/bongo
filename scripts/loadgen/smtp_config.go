package main

import (
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// smtpConfig holds the flags of the smtp subcommand. The names other than
// --rate and --ramp carry an smtp- prefix because all subcommands share one
// FlagSet and a duplicate name would panic for every subcommand.
type smtpConfig struct {
	Rate     float64
	Ramp     string
	Duration time.Duration
	Workers  int
	Timeout  time.Duration
	Summary  string
	Size     int
	// RcptsPerMessage is how many distinct recipients each message has.
	RcptsPerMessage int
}

func registerSMTPFlags(fs *flag.FlagSet, c *smtpConfig) {
	fs.Float64Var(&c.Rate, "rate", 0, "smtp: messages per second to hold (mutually exclusive with --ramp)")
	fs.StringVar(&c.Ramp, "ramp", "", "smtp: start:step:interval:max, for example 50:50:30s:500; raises the rate by step every interval, then holds max until --smtp-duration ends")
	fs.DurationVar(&c.Duration, "smtp-duration", 10*time.Minute, "smtp: how long to send")
	fs.IntVar(&c.Workers, "smtp-workers", 32, "smtp: size of the bounded connection pool; each worker keeps one connection")
	fs.DurationVar(&c.Timeout, "smtp-timeout", 30*time.Second, "smtp: per-command timeout; also bounds dialling and the grace given to in-flight sends on shutdown")
	fs.StringVar(&c.Summary, "smtp-summary", "loadgen-smtp-summary.json", "smtp: path of the JSON summary, written on every exit including SIGINT and SIGTERM")
	fs.IntVar(&c.Size, "smtp-size", 1024, "smtp: message body size in bytes")
	c.RcptsPerMessage = 1
	fs.Var(rcptsPerMessageFlag{&c.RcptsPerMessage}, "rcpts-per-message", "smtp: distinct recipients on each message, taken from the --rcpt list starting at the message's position in it; must not exceed the number of distinct --rcpt addresses")
}

// validateSMTP checks what only smtp needs. Validate lets the target, sender
// and recipient lists be empty because check does not send; sending needs all
// three. It returns the schedule the flags describe.
func validateSMTP(cfg Config) (*schedule, error) {
	c := cfg.SMTP
	var sched *schedule
	switch {
	case c.Rate != 0 && c.Ramp != "":
		return nil, errors.New("--rate and --ramp are mutually exclusive")
	case c.Ramp != "":
		r, err := parseRamp(c.Ramp)
		if err != nil {
			return nil, err
		}
		sched = rampSchedule(r)
	case c.Rate != 0:
		if err := checkRate(c.Rate); err != nil {
			return nil, fmt.Errorf("--rate: %w", err)
		}
		sched = constSchedule(c.Rate)
	default:
		return nil, errors.New("one of --rate or --ramp is required")
	}
	if len(cfg.Targets) == 0 {
		return nil, errors.New("smtp needs at least one --target")
	}
	if len(cfg.Senders) == 0 {
		return nil, errors.New("smtp needs at least one --from")
	}
	if len(cfg.Recipients) == 0 {
		return nil, errors.New("smtp needs at least one --rcpt")
	}
	if c.RcptsPerMessage < 0 {
		return nil, errors.New("--rcpts-per-message must be at least 1")
	}
	// A zero value, as a caller that builds the struct directly leaves it,
	// means one recipient; the flag itself refuses 0.
	if n := len(distinctAddresses(cfg.Recipients)); c.RcptsPerMessage > n {
		return nil, fmt.Errorf("--rcpts-per-message %d is more than the %d distinct --rcpt address(es)", c.RcptsPerMessage, n)
	}
	if c.Duration <= 0 {
		return nil, errors.New("--smtp-duration must be above 0")
	}
	if c.Workers < 1 || c.Workers > 4096 {
		return nil, errors.New("--smtp-workers must be 1-4096")
	}
	if c.Timeout <= 0 {
		return nil, errors.New("--smtp-timeout must be above 0")
	}
	if c.Size < 0 || c.Size > 8<<20 {
		return nil, errors.New("--smtp-size must be 0-8388608")
	}
	if c.Summary == "" {
		return nil, errors.New("--smtp-summary must not be empty")
	}
	return sched, nil
}

// distinctAddresses is addrs without repeats, compared without regard to
// case, in first-seen order.
func distinctAddresses(addrs []string) []string {
	seen := make(map[string]bool, len(addrs))
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		k := strings.ToLower(a)
		if !seen[k] {
			seen[k] = true
			out = append(out, a)
		}
	}
	return out
}

// pickRecipients returns k distinct recipients for message seq: the distinct
// addresses of the list, k of them in a row starting at seq, wrapping round.
// Consecutive messages therefore spread over the whole list. It returns nil
// when the list holds fewer than k distinct addresses, which validation
// refuses first.
func pickRecipients(rcpts []string, seq int64, k int) []string {
	d := distinctAddresses(rcpts)
	if k < 1 || len(d) < k {
		return nil
	}
	out := make([]string, k)
	start := int(seq % int64(len(d)))
	for i := range out {
		out[i] = d[(start+i)%len(d)]
	}
	return out
}

// rcptsPerMessageFlag is an int flag that refuses anything below 1 when it is
// parsed, so --rcpts-per-message 0 is an error and not a silent one.
type rcptsPerMessageFlag struct{ v *int }

func (f rcptsPerMessageFlag) String() string {
	if f.v == nil {
		return "1"
	}
	return strconv.Itoa(*f.v)
}

func (f rcptsPerMessageFlag) Set(s string) error {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return errors.New("must be a whole number of at least 1")
	}
	*f.v = n
	return nil
}
