package netx

import (
	"errors"
	"log/slog"
	"net"
	"time"
)

const (
	acceptRetryMin = 5 * time.Millisecond
	acceptRetryMax = time.Second
)

// Accept returns the next connection of ln. An error other than a closed
// listener, such as running out of file descriptors, is logged and tried again
// after a pause that doubles up to a second: an accept loop that ends on one
// leaves its port open and unanswered until a restart.
func Accept(ln net.Listener, logger *slog.Logger) (net.Conn, error) {
	delay := acceptRetryMin
	for {
		c, err := ln.Accept()
		if err == nil || errors.Is(err, net.ErrClosed) {
			return c, err
		}
		logger.Warn("accept failed, trying again", "addr", ln.Addr().String(), "in", delay, "error", err)
		time.Sleep(delay)
		delay = min(2*delay, acceptRetryMax)
	}
}
