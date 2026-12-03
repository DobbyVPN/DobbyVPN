package controljson

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	"core/log"
)

const PermissionDeniedCode = "PERMISSION_DENIED"

type AuthorizeConn func(net.Conn) (map[string]any, error)

// routineDisconnect requires every leaf of a joined error to describe a
// normal peer shutdown. A routine error must not mask a separate failure.
func routineDisconnect(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !routineDisconnect(child) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return routineDisconnect(wrapped.Unwrap())
	}
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) || isPlatformRoutineDisconnect(err)
}

func Serve(listener net.Listener, handler Handler, authorize AuthorizeConn) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go func() {
			requestErr := serveConn(conn, handler, authorize)
			if err := requestErr; err != nil {
				fields := map[string]any{"error": err.Error()}
				if routineDisconnect(err) {
					log.Debug("CONTROL", "desktop JSON request failed", fields)
				} else {
					log.Warn("CONTROL", "desktop JSON request failed", fields)
				}
			}
		}()
	}
}

func serveConn(conn net.Conn, handler Handler, authorize AuthorizeConn) error {
	if authorize == nil {
		return handler.ServeConn(conn)
	}
	fields, err := authorize(conn)
	if err == nil {
		return handler.ServeConn(conn)
	}
	if fields == nil {
		fields = make(map[string]any)
	}
	fields["error"] = err.Error()
	log.Warn("CONTROL", "desktop JSON client rejected", fields)
	return rejectConn(conn, err.Error())
}

// rejectConn consumes one bounded frame before closing so a legitimate client
// receives the refusal instead of a reset caused by its unread request.
func rejectConn(conn net.Conn, message string) (resultErr error) {
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close desktop control connection: %w", closeErr))
		}
	}()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return fmt.Errorf("set desktop control deadline: %w", err)
	}
	if err := discardRequestLine(bufio.NewReaderSize(conn, 4096), maxRequestBytes); err != nil {
		return err
	}
	return writeFailure(conn, PermissionDeniedCode, message)
}

func discardRequestLine(reader *bufio.Reader, limit int) error {
	size := 0
	for {
		part, err := reader.ReadSlice('\n')
		if len(part) > limit-size {
			return fmt.Errorf("command request exceeds %d bytes", limit)
		}
		size += len(part)
		if err == nil {
			return nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) && size > 0 {
				return nil
			}
			return err
		}
	}
}
