package main

// Extensões da Cora para o spike de voz (P1204-407530):
//   - POST /api/sessions/{sid}/paircode  {"phone": "55..."} -> {"code": "XXXX-XXXX"}
//   - GET  /api/sessions/{sid}/calls/{id}/pcm (WebSocket): frames binários
//     PCM int16 LE 16 kHz mono nos dois sentidos (entra: vai para a chamada;
//     sai: áudio do outro lado).
//   - Gravação de toda chamada em WACALLS_REC_DIR/<callid>-{in,out}.pcm.
// As rotas de logout e de apagar sessão foram tiradas de propósito: nada aqui
// desvincula aparelho.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"wacalls/internal/voip/media"

	"github.com/coder/websocket"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"google.golang.org/protobuf/proto"
)

func init() {
	store.DeviceProps.Os = proto.String("Cora voz")
}

func (s *server) coraRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/sessions/{sid}/paircode", s.handlePairCode)
	mux.HandleFunc("GET /api/sessions/{sid}/calls/{id}/pcm", s.handlePCMSocket)
}

func (s *server) handlePairCode(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionByID(w, r.PathValue("sid"))
	if sess == nil {
		return
	}
	var body struct {
		Phone string `json:"phone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || normalizePhone(body.Phone) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "phone required"})
		return
	}
	if sess.client.Store.ID != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "session already paired"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	code, err := sess.client.PairPhone(ctx, normalizePhone(body.Phone), true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"code": code})
}

// pcmSink entrega o áudio do outro lado a um WebSocket sem travar a mídia.
type pcmSink struct {
	ch     chan []byte
	cancel context.CancelFunc
}

func (p *pcmSink) push(b []byte) {
	select {
	case p.ch <- b:
	default: // cliente lento: descarta o quadro
	}
}

// callRecorder grava o áudio cru de uma chamada.
type callRecorder struct {
	mu      sync.Mutex
	in, out *os.File
}

func newCallRecorder(callID string) *callRecorder {
	dir := os.Getenv("WACALLS_REC_DIR")
	if dir == "" || strings.ContainsAny(callID, "/\\") {
		return nil
	}
	_ = os.MkdirAll(dir, 0o700)
	in, err1 := os.OpenFile(filepath.Join(dir, callID+"-in.pcm"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	out, err2 := os.OpenFile(filepath.Join(dir, callID+"-out.pcm"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err1 != nil || err2 != nil {
		return nil
	}
	return &callRecorder{in: in, out: out}
}

func (c *callRecorder) writeIn(b []byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	_, _ = c.in.Write(b)
	c.mu.Unlock()
}

func (c *callRecorder) writeOut(b []byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	_, _ = c.out.Write(b)
	c.mu.Unlock()
}

func (c *callRecorder) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	_ = c.in.Close()
	_ = c.out.Close()
	c.mu.Unlock()
}

func (r *callRegistry) setSink(callID string, p *pcmSink) (*pcmSink, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ac, ok := r.calls[callID]
	if !ok {
		return nil, false
	}
	old := ac.sink
	ac.sink = p
	return old, true
}

func (r *callRegistry) clearSink(callID string, p *pcmSink) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ac, ok := r.calls[callID]; ok && ac.sink == p {
		ac.sink = nil
	}
}

func (r *callRegistry) sinkOf(callID string) *pcmSink {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ac, ok := r.calls[callID]; ok {
		return ac.sink
	}
	return nil
}

func (s *server) handlePCMSocket(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionByID(w, r.PathValue("sid"))
	if sess == nil {
		return
	}
	callID := r.PathValue("id")
	ac, ok := sess.reg.get(callID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such call"})
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	c.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	sink := &pcmSink{ch: make(chan []byte, 256), cancel: cancel}
	old, found := sess.reg.setSink(callID, sink)
	if !found {
		cancel()
		_ = c.Close(websocket.StatusGoingAway, "call ended")
		return
	}
	if old != nil {
		old.cancel()
	}
	defer func() {
		sess.reg.clearSink(callID, sink)
		cancel()
		_ = c.Close(websocket.StatusNormalClosure, "bye")
	}()

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-sink.ch:
				if err := c.Write(ctx, websocket.MessageBinary, b); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary || len(data) < 2 {
			continue
		}
		ac.rec.writeOut(data)
		ac.cm.FeedCapturedPCM(media.PCMInt16LEToFloat32(data))
	}
}
