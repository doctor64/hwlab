package cc2531

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/faronov/hwlab/pkg/pluginsdk"
)

const packetStream = "packets"

// StartCapture implements pluginsdk.Plugin. The TI capture backend is added by
// the capture implementation step.
func (p *Plugin) StartCapture(context.Context, pluginsdk.CaptureRequest, *pluginsdk.Sink) (pluginsdk.Capture, *pluginsdk.CaptureStart, error) {
	return nil, nil, status.Error(codes.Unimplemented, "cc2531 capture is not implemented yet")
}
