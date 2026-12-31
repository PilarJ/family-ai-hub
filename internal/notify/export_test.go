package notify

import "context"

// For the tests of two attempts at one delivery.

type Delivery = delivery

func (w *Worker) Claim(ctx context.Context) (*Delivery, bool, error) {
	d, more, _, err := w.claim(ctx, nil)
	return d, more, err
}

func (w *Worker) Send(ctx context.Context, d *Delivery) error { return w.send(ctx, d) }
