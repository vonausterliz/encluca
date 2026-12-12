package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// devView è il dispositivo come lo vede la pagina del NAS.
type devView struct {
	Name      string        `json:"name"`
	Connected bool          `json:"connected"`
	SeenAgo   int64         `json:"seenAgo"`
	State     string        `json:"state"`
	Behind    int           `json:"behind"`
	Report    *deviceReport `json:"report"`
	ReportAgo int64         `json:"reportAgo"`
}

// forget porta l'ultimo contatto a due minuti fa.
func (d *Device) forget() {
	d.LastSeen = time.Now().Add(-2 * time.Minute)
	d.seen.Store(d.LastSeen.UnixNano())
}

// adminDevs legge i dispositivi (per nome) e l'intervallo da /admin/api/status.
func adminDevs(t *testing.T, env *testEnv, ac *http.Client) (map[string]devView, int) {
	t.Helper()
	code, b := get(t, ac, env.srv.URL+"/admin/api/status")
	var s struct {
		Devices     []devView `json:"devices"`
		StatusEvery int       `json:"statusEvery"`
	}
	if err := json.Unmarshal(b, &s); code != 200 || err != nil {
		t.Fatalf("stato: %d %v", code, err)
	}
	out := map[string]devView{}
	for _, d := range s.Devices {
		out[d.Name] = d
	}
	return out, s.StatusEvery
}

// report invia un riepilogo come farebbe un computer.
func (env *testEnv) report(t *testing.T, tok, body string) (int, string) {
	t.Helper()
	return env.apiCall(t, http.MethodPost, "/api/v1/status", tok, "2", strings.NewReader(body))
}

func TestDeviceStatusStored(t *testing.T) {
	env := newTestEnv(t)
	ac, tok := adminClient(t, env), env.deviceToken("pc")
	code, body := env.report(t, tok, `{"files":7,"pending":2,"open":true}`)
	if code != 200 || !strings.Contains(body, `"every":10`) {
		t.Fatalf("riepilogo: %d %s", code, body)
	}
	devs, every := adminDevs(t, env, ac)
	d := devs["pc"]
	if !d.Connected || d.State != "sending" || d.Report == nil || d.Report.Files != 7 || !d.Report.Open || every != 10 {
		t.Fatalf("dispositivo: %+v, intervallo %d", d, every)
	}
}

func TestDeviceStatusRejectsBadData(t *testing.T) {
	env := newTestEnv(t)
	ac, tok := adminClient(t, env), env.deviceToken("pc")
	if code, _ := env.report(t, tok, `{"files":7}`); code != 200 {
		t.Fatalf("riepilogo valido: %d", code)
	}
	for _, bad := range []string{"", "xx", "null", `{"files":-1}`, `{"send":{"doneBytes":-1}}`, `{"busy":"<b>"}`,
		`{"files":9,"x":"` + strings.Repeat("a", 5000) + `"}`} {
		if code, _ := env.report(t, tok, bad); code != http.StatusBadRequest {
			t.Errorf("%.40q: %d, atteso 400", bad, code)
		}
	}
	if code, _ := env.apiCall(t, http.MethodGet, "/api/v1/status", tok, "2", nil); code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", code)
	}
	if code, _ := env.report(t, "sbagliato", `{"files":1}`); code != http.StatusUnauthorized {
		t.Errorf("senza token valido: %d", code)
	}
	if devs, _ := adminDevs(t, env, ac); devs["pc"].Report == nil || devs["pc"].Report.Files != 7 {
		t.Errorf("il riepilogo valido è cambiato: %+v", devs["pc"].Report)
	}
}

func TestDeviceStatusRevoked(t *testing.T) {
	env := newTestEnv(t)
	ac, tok := adminClient(t, env), env.deviceToken("pc")
	env.report(t, tok, `{"files":7}`)
	env.hub.mu.Lock()
	id := env.hub.cfg.Devices[0].ID
	env.hub.mu.Unlock()
	req, _ := http.NewRequest(http.MethodDelete, env.srv.URL+"/admin/api/devices?id="+id, strings.NewReader("{}"))
	req.Header.Set("X-Encluca", "1")
	resp, err := ac.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("revoca: %v %v", err, resp)
	}
	resp.Body.Close()
	if code, _ := env.report(t, tok, `{"files":8}`); code != http.StatusUnauthorized {
		t.Fatalf("riepilogo dopo la revoca: %d", code)
	}
	if devs, _ := adminDevs(t, env, ac); len(devs) != 0 {
		t.Fatalf("dispositivo revocato ancora presente: %+v", devs)
	}
}

func TestDeviceState(t *testing.T) {
	env := newTestEnv(t)
	h := env.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	h.idx.Seq = 5
	h.idx.Entries["a"] = &Entry{Seq: 4}
	h.idx.Entries["b"] = &Entry{Seq: 5}
	now := time.Now()
	for _, c := range []struct {
		name   string
		r      *deviceReport
		seen   time.Duration
		state  string
		behind int
	}{
		{"nessun riepilogo", nil, 0, "unknown", 2},
		{"allineato", &deviceReport{Seq: 5}, 0, "aligned", 0},
		{"da ricevere", &deviceReport{Seq: 4}, 0, "receiving", 1},
		{"riceve", &deviceReport{Seq: 5, Recv: &progress{Total: 1}}, 0, "receiving", 0},
		{"in coda", &deviceReport{Seq: 5, Pending: 1}, 0, "sending", 0},
		{"invia", &deviceReport{Seq: 5, Send: &progress{Total: 1}}, 0, "sending", 0},
		{"attesa", &deviceReport{Seq: 4, HeldDeletes: 30}, 0, "waiting", 1},
		{"apertura vince sulla coda", &deviceReport{Seq: 5, Pending: 1, Busy: "apertura"}, 0, "opening", 0},
		{"chiusura", &deviceReport{Seq: 5, Busy: "chiusura"}, 0, "closing", 0},
		{"89 secondi", &deviceReport{Seq: 5}, 89 * time.Second, "aligned", 0},
		{"91 secondi", &deviceReport{Seq: 5, Busy: "apertura"}, 91 * time.Second, "offline", 0},
	} {
		d := &Device{Name: c.name, TokenHash: "x", Report: c.r, ReportAt: now}
		d.seen.Store(now.Add(-c.seen).UnixNano())
		v := h.deviceViewLocked(d, now)
		if v["state"] != c.state || v["behind"] != c.behind || v["connected"] != (c.seen <= deviceOnlineWindow) {
			t.Errorf("%s: %v", c.name, v)
		}
		if _, ok := v["report"]; ok != (c.r != nil) {
			t.Errorf("%s: report presente = %v", c.name, ok)
		}
	}
}

// Un PC non aggiornato non invia riepiloghi, ma si sa che è connesso.
func TestDeviceSeenByOldClient(t *testing.T) {
	env := newTestEnv(t)
	ac, tok := adminClient(t, env), env.deviceToken("vecchio")
	if d, _ := adminDevs(t, env, ac); d["vecchio"].Connected {
		t.Fatal("connesso prima di ogni contatto")
	}
	env.apiCall(t, http.MethodGet, "/api/v1/changes?since=0", tok, "2", nil)
	devs, _ := adminDevs(t, env, ac)
	if d := devs["vecchio"]; !d.Connected || d.State != "unknown" || d.Report != nil {
		t.Fatalf("dispositivo: %+v", d)
	}
}

func TestDeviceStatusSurvivesRestart(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("pc")
	env.report(t, tok, `{"files":7,"seq":3}`)
	env.hub.mu.Lock()
	d := env.hub.cfg.Devices[0]
	d.forget()
	env.hub.mu.Unlock()
	env.apiCall(t, http.MethodGet, "/api/v1/changes?since=3", tok, "2", nil)
	h, err := newHub(env.hub.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.cfg.Devices[0].Report; r == nil || r.Files != 7 || h.cfg.Devices[0].ReportAt.IsZero() {
		t.Fatalf("dopo il riavvio: %+v", h.cfg.Devices[0])
	}
}

func TestDeviceStatusNoExtraWrites(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("pc")
	env.report(t, tok, `{"files":1}`)
	before, err := os.Stat(env.hub.cfgPath())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		env.report(t, tok, `{"files":2}`)
	}
	after, _ := os.Stat(env.hub.cfgPath())
	if !after.ModTime().Equal(before.ModTime()) || !os.SameFile(before, after) {
		t.Fatal("i riepiloghi hanno riscritto la configurazione del NAS")
	}
}

func TestStatusEvery(t *testing.T) {
	env := newTestEnv(t)
	ac, tok := adminClient(t, env), env.deviceToken("pc")
	u := env.srv.URL + "/admin/api/status-every"
	if code, b := postJSON(t, ac, u, map[string]int{"Seconds": 30}); code != 200 {
		t.Fatalf("30 s: %d %s", code, b)
	}
	for _, bad := range []int{0, -5, 7, 86400} {
		if code, _ := postJSON(t, ac, u, map[string]int{"Seconds": bad}); code != http.StatusBadRequest {
			t.Errorf("%d s: %d, atteso 400", bad, code)
		}
	}
	if code, _ := postJSON(t, insecureClient(), u, map[string]int{"Seconds": 60}); code != http.StatusUnauthorized {
		t.Errorf("senza accesso: %d", code)
	}
	if _, body := env.report(t, tok, `{}`); !strings.Contains(body, `"every":30`) {
		t.Errorf("risposta al riepilogo: %s", body)
	}
	if _, every := adminDevs(t, env, ac); every != 30 {
		t.Errorf("intervallo nella pagina: %d", every)
	}
	h, err := newHub(env.hub.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if h.statusEveryLocked() != 30 {
		t.Errorf("dopo il riavvio: %d", h.statusEveryLocked())
	}
}

// Un file grande si trasferisce con una sola richiesta, anche per più di 90 secondi: finché
// passano dati il computer è connesso.
func TestDeviceConnectedDuringTransfer(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("pc")
	h, d := env.hub, env.hub.cfg.Devices[0]
	connected := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.deviceViewLocked(d, time.Now())["connected"].(bool)
	}
	forget := func() { h.mu.Lock(); d.forget(); h.mu.Unlock() }
	srv := h.withDevice(func(w http.ResponseWriter, r *http.Request, _ *Device) {
		forget()
		if connected() {
			t.Error("connesso senza contatti")
		}
		r.Body.Read(make([]byte, 4))
		if !connected() {
			t.Error("invio in corso: non connesso")
		}
		forget()
		w.Write([]byte("dati"))
		if !connected() {
			t.Error("ricezione in corso: non connesso")
		}
	})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/file", strings.NewReader("dati"))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Encluca-Proto", "2")
	srv(httptest.NewRecorder(), req)
}

func devOf(env *testEnv) (map[string]any, *Device) {
	env.hub.mu.Lock()
	defer env.hub.mu.Unlock()
	d := env.hub.cfg.Devices[0]
	return env.hub.deviceViewLocked(d, time.Now()), d
}

// Il computer ha già ricevuto modifiche che il NAS non conosce più (indice perso o copia
// precedente): non è "allineato", nemmeno dopo che il NAS ha superato di nuovo quel numero.
func TestDeviceAheadOfHub(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("pc")
	env.report(t, tok, `{"seq":500}`)
	if v, _ := devOf(env); v["state"] != "diverged" {
		t.Fatalf("stato: %v", v["state"])
	}
	env.hub.mu.Lock()
	env.hub.idx.Seq = 600
	env.hub.mu.Unlock()
	env.apiCall(t, http.MethodGet, "/api/v1/changes?since=600", tok, "2", nil)
	env.report(t, tok, `{"seq":600}`)
	if v, _ := devOf(env); v["state"] != "diverged" {
		t.Fatalf("dopo nuove modifiche: %v", v["state"])
	}
}

func TestDeviceAheadSeenFromChanges(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("pc")
	env.report(t, tok, `{}`)
	env.apiCall(t, http.MethodGet, "/api/v1/changes?since=500", tok, "2", nil)
	if v, _ := devOf(env); v["state"] != "diverged" {
		t.Fatalf("stato: %v", v["state"])
	}
}

// Un riepilogo preparato prima dell'ultima /changes ma arrivato dopo non fa tornare il
// computer "in ricezione".
func TestDeviceLateReport(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("pc")
	env.hub.mu.Lock()
	env.hub.idx.Seq = 5
	env.hub.idx.Entries["a"] = &Entry{Path: "a", Seq: 5}
	env.hub.mu.Unlock()
	env.apiCall(t, http.MethodGet, "/api/v1/changes?since=5", tok, "2", nil)
	env.report(t, tok, `{"seq":4}`)
	if v, _ := devOf(env); v["state"] != "aligned" || v["behind"] != 0 {
		t.Fatalf("stato: %v", v)
	}
}

// Orologio del NAS tornato indietro: un contatto nel futuro non vale come connessione, e
// un computer che si fa sentire torna connesso e il contatto viene salvato.
func TestDeviceClockBack(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("pc")
	future := time.Now().Add(time.Hour)
	env.hub.mu.Lock()
	env.hub.cfg.Devices[0].LastSeen = future
	env.hub.mu.Unlock()
	if v, _ := devOf(env); v["connected"] != false || v["seenAgo"].(int64) < 0 {
		t.Fatalf("contatto nel futuro: %v", v)
	}
	env.apiCall(t, http.MethodGet, "/api/v1/changes?since=0", tok, "2", nil)
	v, d := devOf(env)
	if v["connected"] != true || !d.LastSeen.Before(future) {
		t.Fatalf("dopo un contatto: %v, salvato %v", v, d.LastSeen)
	}
}

// All'arresto ordinato il NAS salva gli ultimi riepiloghi, anche quelli dell'ultimo minuto.
func TestDeviceStatusSavedOnStop(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("pc")
	env.report(t, tok, `{"files":1}`)
	env.report(t, tok, `{"files":2}`)
	t.Setenv("ENCLUCA_UPDATE_API", "http://127.0.0.1:1") // niente richieste a internet
	env.hub.listen = "127.0.0.1:0"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- env.hub.run(ctx) }()
	time.Sleep(200 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h, err := newHub(env.hub.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if r := h.cfg.Devices[0].Report; r == nil || r.Files != 2 {
		t.Fatalf("riepilogo salvato: %+v", r)
	}
}
