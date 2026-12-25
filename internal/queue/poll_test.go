package queue

import "context"

// poll runs one round to its end: every message that is due now is attempted.
func (w *Worker) poll(ctx context.Context) {
	d := newDispatcher(w)
	d.refresh()
	for d.start(ctx); len(d.running) > 0; d.start(ctx) {
		<-d.done
	}
}
