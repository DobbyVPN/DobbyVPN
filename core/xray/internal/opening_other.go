//go:build !linux || android

package internal

import (
	"context"
	"net"
	"time"
)

func traceEndpointOpening(_ context.Context, conn net.Conn, _ time.Time) net.Conn { return conn }
