package templates

import "context"

type clientCertLoginKey struct{}

// WithClientCertLogin marks the request context so the login page offers the
// certificate button. It is set from configuration alone, never from what the
// request presented.
func WithClientCertLogin(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientCertLoginKey{}, true)
}

func clientCertLoginFromCtx(ctx context.Context) bool {
	v, _ := ctx.Value(clientCertLoginKey{}).(bool)
	return v
}
