//go:build !linux

package runner

import (
	"context"
	"errors"
	"io"
)

type WorkerAdmitBrokerConfig struct {
	SocketPath    string
	JobID         string
	OuterScope    string
	ParentScopeID string
	Signature     string
}

func RunWorkerAdmitBroker(ctx context.Context, cfg WorkerAdmitBrokerConfig, stdin io.Reader, stdout io.Writer) error {
	return errors.New("aitest worker-admit-broker: unsupported on this platform")
}
