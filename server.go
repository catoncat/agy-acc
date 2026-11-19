package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

type Server struct {
	mgr        *Manager
	hub        *wsHub
	reloadFunc func(ReloadRexOptions) (int, int)
}

func NewServer(mgr *Manager) *Server {
	return &Server{
		mgr:        mgr,
		hub:        newWSHub(),
		reloadFunc: reloadAgyRexPanes,
	}
}

func (s *Server) runReload(opts ReloadRexOptions) (int, int) {
	if s.reloadFunc != nil {
		return s.reloadFunc(opts)
	}
	return reloadAgyRexPanes(opts)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"ok":false,"error":"marshal failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(append(data, '\n'))
}

func writeErrJSON(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{
		"ok":    false,
		"error": msg,
	})
}

func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	return json.Unmarshal(body, dst)
}

func (s *Server) broadcastStatus(st StatusResponse) {
	st.ReloadedPanes = nil
	st.SkippedBusy = nil
	if data, err := json.Marshal(st); err == nil {
		s.hub.broadcastText(data)
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh")))
	force := q == "1" || q == "true" || q == "yes"
	st, changed := s.mgr.GetStatus(force)
	if force || changed {
		s.broadcastStatus(st)
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID            string   `json:"id"`
		ReloadRex     *bool    `json:"reloadRex"`
		BlockID       string   `json:"blockId"`
		ExcludeBlocks []string `json:"excludeBlocks"`
		IncludeBlocks []string `json:"includeBlocks"`
		Force         bool     `json:"force"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		writeErrJSON(w, http.StatusBadRequest, "missing target slot id")
		return
	}

	_, shouldReload, err := s.mgr.SwitchSlot(req.ID, req.ReloadRex)
	if err != nil {
		writeErrJSON(w, http.StatusNotFound, err.Error())
		return
	}

	// Broadcast immediate slot flip to connected WS listeners
	stImmediate, _ := s.mgr.GetStatus(false)
	s.broadcastStatus(stImmediate)

	reloaded := 0
	skippedBusy := 0
	if shouldReload {
		activeSlot := s.mgr.ActiveSlotNum()
		reloaded, skippedBusy = s.runReload(ReloadRexOptions{
			BlockID:       req.BlockID,
			IncludeBlocks: req.IncludeBlocks,
			ExcludeBlocks: req.ExcludeBlocks,
			Force:         req.Force,
			AccountSlot:   activeSlot,
			TargetSlot:    activeSlot,
		})
		if reloaded > 0 {
			time.Sleep(250 * time.Millisecond)
			// Schedule a post-reload sync in case resumed agy refreshes a standby account's OAuth token
			go func() {
				time.Sleep(3500 * time.Millisecond)
				stLater, changed := s.mgr.GetStatus(false)
				if changed {
					s.broadcastStatus(stLater)
				}
			}()
		}
	}

	stFinal, _ := s.mgr.GetStatus(false)
	s.broadcastStatus(stFinal)
	stFinal.ReloadedPanes = &reloaded
	stFinal.SkippedBusy = &skippedBusy
	writeJSON(w, http.StatusOK, stFinal)
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		AutoReloadRex *bool `json:"autoReloadRex"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.AutoReloadRex == nil {
		st, _ := s.mgr.GetStatus(false)
		writeJSON(w, http.StatusOK, st)
		return
	}
	st := s.mgr.SetAutoReloadRex(*req.AutoReloadRex)
	s.broadcastStatus(st)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleReloadRex(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		BlockID       string   `json:"blockId"`
		ExcludeBlocks []string `json:"excludeBlocks"`
		IncludeBlocks []string `json:"includeBlocks"`
		Force         bool     `json:"force"`
		TargetSlot    int      `json:"targetSlot"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.TargetSlot < 0 || (req.TargetSlot > 0 && !s.mgr.HasSlotNumber(req.TargetSlot)) {
		writeErrJSON(w, http.StatusBadRequest, "invalid or unconfigured targetSlot")
		return
	}
	reloaded, skippedBusy := s.runReload(ReloadRexOptions{
		BlockID:       req.BlockID,
		IncludeBlocks: req.IncludeBlocks,
		ExcludeBlocks: req.ExcludeBlocks,
		Force:         req.Force,
		AccountSlot:   s.mgr.ActiveSlotNum(),
		TargetSlot:    req.TargetSlot,
	})
	if reloaded > 0 {
		time.Sleep(250 * time.Millisecond)
	}
	st, _ := s.mgr.GetStatus(false)
	s.broadcastStatus(st)
	st.ReloadedPanes = &reloaded
	st.SkippedBusy = &skippedBusy
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st, _ := s.mgr.GetStatus(true)
	s.broadcastStatus(st)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleCapture(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		SourceSlot int    `json:"sourceSlot"`
		Slot       int    `json:"slot"`
		Label      string `json:"label"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	_, st, err := s.mgr.CaptureKeyringFromSlotHome(req.SourceSlot, req.Slot, req.Label)
	if err != nil {
		writeErrJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	s.broadcastStatus(st)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleLabel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	st, err := s.mgr.SetLabel(req.ID, req.Label)
	if err != nil {
		writeErrJSON(w, http.StatusNotFound, err.Error())
		return
	}
	s.broadcastStatus(st)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	st, err := s.mgr.RemoveSlot(req.ID)
	if err != nil {
		writeErrJSON(w, http.StatusNotFound, err.Error())
		return
	}
	s.broadcastStatus(st)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleSwap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		SlotA int `json:"slotA"`
		SlotB int `json:"slotB"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeErrJSON(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	st, err := s.mgr.SwapSlots(req.SlotA, req.SlotB)
	if err != nil {
		writeErrJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	s.broadcastStatus(st)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErrJSON(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st, _ := s.mgr.GetStatus(false)
	st.ReloadedPanes = nil
	st.SkippedBusy = nil
	initial, _ := json.Marshal(st)
	upgradeWebSocket(w, r, s.hub, initial)
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/__agy/status", s.handleStatus)
	mux.HandleFunc("/__agy/switch", s.handleSwitch)
	mux.HandleFunc("/__agy/settings", s.handleSettings)
	mux.HandleFunc("/__agy/reload-rex", s.handleReloadRex)
	mux.HandleFunc("/__agy/refresh", s.handleRefresh)
	mux.HandleFunc("/__agy/capture", s.handleCapture)
	mux.HandleFunc("/__agy/label", s.handleLabel)
	mux.HandleFunc("/__agy/remove", s.handleRemove)
	mux.HandleFunc("/__agy/swap", s.handleSwap)
	mux.HandleFunc("/__agy/ws", s.handleWS)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": appVersion})
	})
	return mux
}

func runDaemon(listenAddr string) error {
	if listenAddr == "" {
		listenAddr = resolveListenAddr()
	}
	mgr := NewManager(resolveSlotsFile())
	// Initial Keychain sync & quota warm-up on daemon startup
	initialStatus, _ := mgr.GetStatus(false)
	log.Printf("agy-acc daemon initialized (%d account slot(s), active=%q)", len(initialStatus.Accounts), initialStatus.ActiveID)

	srv := NewServer(mgr)

	// Gentle 10-minute background sync & cache check
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			st, changed := mgr.GetStatus(false)
			if changed {
				srv.broadcastStatus(st)
			}
		}
	}()

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	log.Printf("agy-acc daemon listening on http://%s", listenAddr)

	httpServer := &http.Server{
		Handler:           srv.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	err = httpServer.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
