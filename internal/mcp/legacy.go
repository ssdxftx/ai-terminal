package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// maxRPCBody mirrors the Streamable HTTP transport's default request bound.
// It is slightly larger than the largest single tool payload so JSON framing
// does not reject a legal 8 MiB fs_write.
const maxRPCBody = maxMCPBodyBytes

const (
	maxBatchResponseBytes = 16 << 20
	maxBatchDuration      = 2 * time.Minute
)

// legacyProbeBytes bounds how much of a request is buffered just to decide
// which transport should handle it. The remainder stays streamed.
const legacyProbeBytes = 64 << 10

type replayReadCloser struct {
	io.Reader
	io.Closer
}

// compatHandler routes legacy clients that skip the session handshake to the
// stateless JSON-RPC handler and everyone else to the Streamable HTTP
// transport. This lets one URL serve both current and older clients.
func (s *Server) compatHandler() http.Handler {
	stateless := s.statelessHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get(mcp.HeaderSessionID) != "" {
			s.http.ServeHTTP(w, r)
			return
		}
		limited := http.MaxBytesReader(w, r.Body, maxRPCBody)
		probe, err := io.ReadAll(io.LimitReader(limited, legacyProbeBytes))
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeRPCStatus(w, http.StatusRequestEntityTooLarge, nil, mcp.INVALID_REQUEST, "request body too large")
			} else {
				writeRPCStatus(w, http.StatusBadRequest, nil, mcp.INVALID_REQUEST, "read request body")
			}
			return
		}
		// Keep the original body open. Closing it here makes every read past
		// the probe fail, which turns large legacy requests into a spurious
		// 413. Replay the probe and let the transport/server close the wrapper.
		r.Body = &replayReadCloser{
			Reader: io.MultiReader(bytes.NewReader(probe), limited),
			Closer: limited,
		}
		legacy := legacyStatelessRequest(r, probe)
		if !legacy && len(probe) == legacyProbeBytes {
			// The probe was truncated. Use the method token near the start of
			// the JSON rather than buffering the entire request.
			legacy = legacyStatelessPrefix(probe)
		}
		if !legacy {
			s.http.ServeHTTP(w, r)
			return
		}
		stateless.ServeHTTP(w, r)
	})
}

// legacyStatelessRequest reports whether a POST should be served without the
// initialize/session handshake. Modern protocol requests and initialize
// messages must keep going through the Streamable HTTP transport.
func legacyStatelessRequest(r *http.Request, body []byte) bool {
	if mcp.IsModernProtocol(r.Header.Get(mcp.HeaderProtocolVersion)) {
		return false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	// JSON-RPC batches are only used by legacy clients.
	if trimmed[0] == '[' {
		return true
	}
	var peek struct {
		Method string `json:"method"`
		Params struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal(trimmed, &peek); err != nil {
		return false
	}
	if peek.Method == "" || peek.Method == string(mcp.MethodInitialize) {
		return false
	}
	if raw, ok := peek.Params.Meta[mcp.MetaKeyProtocolVersion]; ok {
		var version string
		if json.Unmarshal(raw, &version) == nil && mcp.IsModernProtocol(version) {
			return false
		}
	}
	return true
}

// statelessHandler serves plain JSON-RPC over HTTP without sessions. It is
// mounted at /mcp/rpc and used as the /mcp fallback for older clients.
func (s *Server) statelessHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeRPCStatus(w, http.StatusMethodNotAllowed, nil, mcp.INVALID_REQUEST, "method not allowed")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRPCBody))
		if err != nil {
			writeRPCStatus(w, http.StatusRequestEntityTooLarge, nil, mcp.INVALID_REQUEST, "request body too large")
			return
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 {
			writeRPCStatus(w, http.StatusBadRequest, nil, mcp.INVALID_REQUEST, "empty request body")
			return
		}
		ctx := s.injectRequest(r.Context(), r)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")

		if trimmed[0] == '[' {
			var messages []json.RawMessage
			if err := json.Unmarshal(trimmed, &messages); err != nil {
				writeRPCStatus(w, http.StatusBadRequest, nil, mcp.PARSE_ERROR, "parse error")
				return
			}
			if len(messages) > maxBatchMessages {
				writeRPCStatus(w, http.StatusRequestEntityTooLarge, nil, mcp.INVALID_REQUEST, "too many batch messages")
				return
			}
			batchCtx, cancel := context.WithTimeout(ctx, maxBatchDuration)
			defer cancel()
			out := make([]json.RawMessage, 0, len(messages))
			responseBytes := 0
			for _, msg := range messages {
				if err := batchCtx.Err(); err != nil {
					writeRPCStatus(w, http.StatusGatewayTimeout, nil, mcp.INTERNAL_ERROR, "batch timed out")
					return
				}
				resp := s.core.HandleMessage(batchCtx, msg)
				if resp == nil {
					continue
				}
				encoded, err := json.Marshal(resp)
				if err != nil {
					encoded = rpcErrorResponse(nil, mcp.INTERNAL_ERROR, "encode response")
				}
				if responseBytes+len(encoded)+1 > maxBatchResponseBytes {
					writeRPCStatus(w, http.StatusRequestEntityTooLarge, nil, mcp.INVALID_REQUEST, "batch response too large")
					return
				}
				responseBytes += len(encoded) + 1
				out = append(out, encoded)
			}
			if err := batchCtx.Err(); err != nil {
				writeRPCStatus(w, http.StatusGatewayTimeout, nil, mcp.INTERNAL_ERROR, "batch timed out")
				return
			}
			if len(out) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				writeRPCStatus(w, http.StatusInternalServerError, nil, mcp.INTERNAL_ERROR, "encode response")
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(encoded)
			return
		}

		resp := s.core.HandleMessage(ctx, trimmed)
		if resp == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		encoded, err := json.Marshal(resp)
		if err != nil {
			writeRPCStatus(w, http.StatusInternalServerError, nil, mcp.INTERNAL_ERROR, "encode response")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(encoded)
	})
}

// normalizeLegacySession accepts the sessionId spellings used by older SSE
// clients before the message endpoint reads the query string.
func normalizeLegacySession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("sessionId") == "" {
			for _, key := range []string{"session_id", "session", "sid"} {
				if v := q.Get(key); v != "" {
					q.Set("sessionId", v)
					r.URL.RawQuery = q.Encode()
					break
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func rpcErrorResponse(id any, code int, message string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
	return b
}

func writeRPCStatus(w http.ResponseWriter, status int, id any, code int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}

func legacyStatelessPrefix(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '[' {
		return true
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var stack []byte
	method := ""
	pendingKey := ""
	readKey := false
	modern := false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, '{')
				readKey = true
			case '[':
				stack = append(stack, '[')
				readKey = false
			case '}', ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
				pendingKey = ""
				readKey = len(stack) > 0 && stack[len(stack)-1] == '{'
			}
		case string:
			if readKey && len(stack) > 0 && stack[len(stack)-1] == '{' {
				pendingKey = t
				readKey = false
				continue
			}
			if pendingKey == "method" && len(stack) == 1 {
				method = t
			}
			if pendingKey == mcp.MetaKeyProtocolVersion && mcp.IsModernProtocol(t) {
				modern = true
			}
			pendingKey = ""
			readKey = len(stack) > 0 && stack[len(stack)-1] == '{'
		default:
			pendingKey = ""
			readKey = len(stack) > 0 && stack[len(stack)-1] == '{'
		}
	}
	return method != "" && method != string(mcp.MethodInitialize) && !modern
}
