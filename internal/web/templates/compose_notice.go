package templates

import "context"

type composeNoticeKey struct{}

// WithComposeNotice sets a short notice the compose form shows under the To
// field, such as a contact group that is larger than the recipient limit.
func WithComposeNotice(ctx context.Context, notice string) context.Context {
	return context.WithValue(ctx, composeNoticeKey{}, notice)
}

func composeNotice(ctx context.Context) string {
	s, _ := ctx.Value(composeNoticeKey{}).(string)
	return s
}

type composeSignatureKey struct{}

// WithComposeSignature sets the user's plain-text signature block. The compose
// form needs it to move the text between the plain editor, which shows the
// signature, and the rich editor, where the server adds it on send.
func WithComposeSignature(ctx context.Context, block string) context.Context {
	return context.WithValue(ctx, composeSignatureKey{}, block)
}

func composeSignature(ctx context.Context) string {
	s, _ := ctx.Value(composeSignatureKey{}).(string)
	return s
}
