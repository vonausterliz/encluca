package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"time"
)

// Stato dei computer nella pagina del NAS. Ogni computer invia a intervalli regolari un
// riepilogo fatto solo di numeri e stati (mai nomi di file: il NAS conserva dati cifrati);
// il NAS lo conserva nel dispositivo e calcola connessione e stato con il proprio orologio.

// deviceReport è il riepilogo inviato da un computer (vedi devreport.go).
type deviceReport struct {
	Seq         int64     `json:"seq"` // ultima modifica del NAS già ricevuta
	Files       int       `json:"files"`
	Pending     int       `json:"pending"`
	Conflicts   int       `json:"conflicts"`
	Problems    int       `json:"problems"`
	HeldDeletes int       `json:"heldDeletes"` // eliminazioni in attesa di conferma, nei due versi
	Open        bool      `json:"open"`
	Busy        string    `json:"busy,omitempty"` // "" | "apertura" | "chiusura"
	Send        *progress `json:"send,omitempty"`
	Recv        *progress `json:"recv,omitempty"`
}

const (
	// deviceOnlineWindow: senza contatti per più di così il computer è "non connesso". I
	// computer chiamano /changes ogni 25 secondi, qualunque sia l'intervallo dei riepiloghi.
	deviceOnlineWindow = 90 * time.Second
	// defaultStatusEvery: secondi tra due riepiloghi, se l'amministratore non sceglie altro
	defaultStatusEvery = 10
	maxReportSize      = 4 << 10
)

// validStatusEvery: gli intervalli offerti dalla pagina del NAS (secondi).
func validStatusEvery(sec int) bool { return slices.Contains([]int{5, 10, 30, 60, 300}, sec) }

func (p *progress) valid() bool {
	return p == nil || p.Done >= 0 && p.Total >= 0 && p.DoneBytes >= 0 && p.TotalBytes >= 0
}

func (r *deviceReport) valid() bool {
	return r.Seq >= 0 && r.Files >= 0 && r.Pending >= 0 && r.Conflicts >= 0 && r.Problems >= 0 && r.HeldDeletes >= 0 &&
		(r.Busy == "" || r.Busy == "apertura" || r.Busy == "chiusura") && r.Send.valid() && r.Recv.valid()
}

func (h *Hub) statusEveryLocked() int {
	if validStatusEvery(h.cfg.StatusEvery) {
		return h.cfg.StatusEvery
	}
	return defaultStatusEvery
}

// apiDeviceStatus riceve il riepilogo di un computer. Non salva su disco: lo fa deviceAuth,
// al massimo una volta al minuto, insieme all'ultimo contatto.
func (h *Hub) apiDeviceStatus(w http.ResponseWriter, r *http.Request, d *Device) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, T("metodo non ammesso"))
		return
	}
	var rep *deviceReport
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxReportSize)).Decode(&rep)
	if err != nil || rep == nil || !rep.valid() {
		writeErr(w, http.StatusBadRequest, T("dati non validi"))
		return
	}
	h.mu.Lock()
	d.Report, d.ReportAt, d.seq = rep, time.Now(), rep.Seq
	every := h.statusEveryLocked()
	h.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]int{"every": every})
}

// deviceViewLocked è la parte di /admin/api/status che dice cosa sta facendo un computer.
func (h *Hub) deviceViewLocked(d *Device, now time.Time) map[string]any {
	seen := d.LastSeen
	if d.seen.After(seen) {
		seen = d.seen
	}
	ago := now.Sub(seen)
	connected := !seen.IsZero() && ago <= deviceOnlineWindow
	seq := d.seq
	if seq == 0 && d.Report != nil {
		seq = d.Report.Seq // NAS riavviato: vale l'ultimo riepilogo salvato
	}
	behind := 0
	for _, e := range h.idx.Entries {
		if e.Seq > seq {
			behind++
		}
	}
	v := map[string]any{"connected": connected, "seenAgo": int64(ago.Seconds()), "behind": behind,
		"state": deviceState(d.Report, connected, behind)}
	if d.Report != nil {
		v["report"], v["reportAgo"] = d.Report, int64(now.Sub(d.ReportAt).Seconds())
	}
	return v
}

func deviceState(r *deviceReport, connected bool, behind int) string {
	switch {
	case r == nil:
		return "unknown" // versione di encluca che non invia il riepilogo
	case !connected:
		return "offline"
	case r.Busy == "apertura":
		return "opening"
	case r.Busy == "chiusura":
		return "closing"
	case r.HeldDeletes > 0:
		return "waiting"
	case r.Recv != nil || behind > 0:
		return "receiving"
	case r.Send != nil || r.Pending > 0:
		return "sending"
	}
	return "aligned"
}

// adminStatusEvery imposta l'intervallo dei riepiloghi: i computer lo ricevono nella
// risposta al riepilogo successivo.
func (h *Hub) adminStatusEvery(w http.ResponseWriter, r *http.Request) {
	var body struct{ Seconds int }
	if readBody(r, &body) != nil || !validStatusEvery(body.Seconds) {
		writeErr(w, http.StatusBadRequest, T("dati non validi"))
		return
	}
	h.mu.Lock()
	h.cfg.StatusEvery = body.Seconds
	err := h.saveCfg()
	h.mu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
