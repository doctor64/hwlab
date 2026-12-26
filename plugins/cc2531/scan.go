package cc2531

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// scan is added by the channel-scan implementation step.
func (p *Plugin) scan(context.Context, string, map[string]any) (map[string]any, error) {
	return nil, status.Error(codes.Unimplemented, "cc2531 scan is not implemented yet")
}
