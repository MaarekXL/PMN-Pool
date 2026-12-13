package gostratum

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/zap"
)

// maxLineSize caps a single stratum line. A v3 submit or an audit opening carries
// hex-encoded proofs, so lines can be large.
const maxLineSize = 8 * 1024 * 1024
const maxPublicHandshakeLine = 8 * 1024

func spawnClientListener(ctx *StratumContext, connection net.Conn, s *StratumListener) error {
	defer ctx.Disconnect()
	stop := context.AfterFunc(ctx.parentContext, func() { connection.Close() })
	defer stop()

	reader := bufio.NewReaderSize(connection, 64*1024)
	pending := make([]byte, 0, 1024)
	var frameBytes int64
	releaseFrame := func() {
		if frameBytes != 0 {
			s.usedFrameBytes.Add(-frameBytes)
			frameBytes = 0
		}
	}
	defer releaseFrame()
	connectedAt := time.Now()
	frameStarted := connectedAt
	lastEvent := connectedAt
	for {
		now := time.Now()
		authorized := ctx.IsAuthorized()
		if !authorized && now.Sub(connectedAt) > 30*time.Second {
			return errors.New("authorization deadline exceeded")
		}
		if len(pending) == 0 {
			frameStarted = now
		} else if now.Sub(frameStarted) > 30*time.Second {
			return errors.New("frame deadline exceeded")
		}
		deadline := now.Add(5 * time.Second)
		if authorized && s.IdleTimeout > 0 {
			idleDeadline := lastEvent.Add(s.IdleTimeout)
			if !now.Before(idleDeadline) {
				return errors.New("stratum idle deadline exceeded")
			}
			if idleDeadline.Before(deadline) {
				deadline = idleDeadline
			}
		}
		if err := connection.SetReadDeadline(deadline); err != nil {
			return err
		}
		chunk, err := reader.ReadSlice('\n')
		// Partial lines survive read deadlines: keep accumulating until the newline.
		limit := maxLineSize
		if ctx.PublicPool && !authorized {
			limit = maxPublicHandshakeLine
		}
		if len(pending)+len(chunk) > limit {
			return errors.Errorf("stratum line exceeds %d bytes", limit)
		}
		if s.MaxFrameBytes > 0 && len(chunk) > 0 {
			size := int64(len(chunk))
			if !s.reserveFrameBytes(size) {
				return errors.New("shared Stratum frame budget exceeded")
			}
			frameBytes += size
		}
		pending = append(pending, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if ctx.parentContext.Err() != nil {
					return ctx.parentContext.Err()
				}
				continue
			}
			ctx.Logger.Error("error reading from socket", zap.Error(err))
			return errors.Wrap(err, "error reading from connection")
		}
		line := string(bytes.Trim(pending, " \r\n"))
		pending = pending[:0]
		if cap(pending) > 64*1024 {
			pending = nil
		}
		if len(line) == 0 {
			releaseFrame()
			continue
		}
		event, err := UnmarshalEvent(line)
		if err != nil {
			ctx.Logger.Error("error unmarshalling event")
			return err
		}
		if ctx.PublicPool && !validPublicRequestID(event.Id) {
			return errors.New("invalid Stratum request id")
		}
		if err := s.HandleEvent(ctx, event); err != nil {
			return err
		}
		releaseFrame()
		lastEvent = time.Now()
	}
}

func validPublicRequestID(id any) bool {
	switch value := id.(type) {
	case nil:
		return true
	case json.Number:
		return len(value) <= 64
	case string:
		return len(value) <= 128
	default:
		return false
	}
}
