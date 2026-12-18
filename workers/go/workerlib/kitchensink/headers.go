package kitchensink

import (
	"context"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/workflow"
)

type headersKey struct{}

func withHeaders(ctx workflow.Context, headers map[string]*common.Payload) workflow.Context {
	if len(headers) == 0 {
		return ctx
	}
	return workflow.WithValue(ctx, headersKey{}, headers)
}

// HeaderPropagator sends the action's raw header payloads without inheriting inbound headers.
type HeaderPropagator struct{}

func (HeaderPropagator) Inject(context.Context, workflow.HeaderWriter) error { return nil }

func (HeaderPropagator) Extract(ctx context.Context, _ workflow.HeaderReader) (context.Context, error) {
	return ctx, nil
}

func (HeaderPropagator) InjectFromWorkflow(ctx workflow.Context, writer workflow.HeaderWriter) error {
	headers, _ := ctx.Value(headersKey{}).(map[string]*common.Payload)
	for key, payload := range headers {
		writer.Set(key, payload)
	}
	return nil
}

func (HeaderPropagator) ExtractToWorkflow(ctx workflow.Context, _ workflow.HeaderReader) (workflow.Context, error) {
	return ctx, nil
}
