package api

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"time"

	"golang.org/x/sys/unix"
)

type peerKey struct{}

// peer identifies the process on the other end of the unix socket, for the
// audit trail of mutating requests.
type peer struct {
	UID, GID uint32
	PID      int32
}

// peerContext attaches SO_PEERCRED of a unix connection to its context.
func peerContext(ctx context.Context, c net.Conn) context.Context {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return ctx
	}
	var cred *unix.Ucred
	_ = raw.Control(func(fd uintptr) {
		cred, err = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil || cred == nil {
		return ctx
	}
	return context.WithValue(ctx, peerKey{}, peer{UID: cred.Uid, GID: cred.Gid, PID: cred.Pid})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// middleware adds a per-request timeout, panic recovery and a request log.
// Bodies are never logged: they may carry credentials.
func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		rec := &statusRecorder{ResponseWriter: w}
		defer func() {
			if p := recover(); p != nil {
				s.log.Error("panic serving request", "method", r.Method, "path", r.URL.Path,
					"panic", p, "stack", string(debug.Stack()))
				if rec.status == 0 {
					writeError(rec, fmt.Errorf("internal error"))
				}
			}
			if rec.status == 0 {
				rec.status = http.StatusOK // handler returned without writing
			}
			attrs := []any{"method", r.Method, "path", r.URL.Path, "status", rec.status,
				"duration", time.Since(start).Round(time.Microsecond)}
			if p, ok := r.Context().Value(peerKey{}).(peer); ok {
				attrs = append(attrs, "uid", p.UID, "pid", p.PID)
			}
			// Reads are frequent (shell completion, watch loops); keep them
			// out of the default log level.
			level := slog.LevelInfo
			if r.Method == http.MethodGet {
				level = slog.LevelDebug
			}
			if rec.status >= 500 {
				level = slog.LevelWarn
			}
			s.log.Log(r.Context(), level, "api request", attrs...)
		}()
		next.ServeHTTP(rec, r.WithContext(ctx))
	})
}
