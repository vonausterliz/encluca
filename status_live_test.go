package main

import (
	"testing"
	"time"
)

// statusWithin chiama Status in una goroutine e fallisce se non risponde entro d.
func statusWithin(t *testing.T, c *Client, d time.Duration) map[string]any {
	t.Helper()
	ch := make(chan map[string]any, 1)
	go func() { ch <- c.Status() }()
	select {
	case s := <-ch:
		return s
	case <-time.After(d):
		t.Fatalf("Status non ha risposto entro %v", d)
		return nil
	}
}

// Un'operazione lunga che tiene il lock (apertura o chiusura di molti GB) non deve
// bloccare la pagina: Status risponde con l'ultimo stato e l'operazione in corso.
func TestStatusAnswersWhileLocked(t *testing.T) {
	c := newTestEnv(t).newClient("pc")
	if err := c.CreateVault(testPw); err != nil {
		t.Fatal(err)
	}
	if s := statusWithin(t, c, 2*time.Second); s["open"] != true {
		t.Fatalf("open: %v", s["open"])
	}
	c.mu.Lock()
	c.setBusyLocked("chiusura")
	s := statusWithin(t, c, 2*time.Second)
	c.setBusyLocked("")
	c.mu.Unlock()
	if s["busy"] != "chiusura" {
		t.Fatalf("busy: %v", s["busy"])
	}
	if s["stale"] != true {
		t.Fatalf("stale: %v", s["stale"])
	}
	if s["open"] != true || s["version"] != Version {
		t.Fatalf("ultimo stato non riusato: %v", s)
	}
	if s := statusWithin(t, c, 2*time.Second); s["stale"] == true || s["busy"] != "" {
		t.Fatalf("dopo l'operazione: stale=%v busy=%v", s["stale"], s["busy"])
	}
}

// Durante l'apertura la pagina vede quanti file sono già stati decifrati.
func TestOpenReportsProgress(t *testing.T) {
	_, a, _ := twoOpen(t)
	for _, n := range []string{"uno.txt", "due.txt", "tre.txt"} {
		writeWork(t, a, n, "contenuto di "+n)
	}
	a.mu.Lock()
	a.scanLocked(false)
	a.mu.Unlock()
	waitFor(t, "niente in coda", func() bool { return pendingCount(a) == 0 })
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	statusWithin(t, a, 2*time.Second) // la pagina chiede lo stato ogni 2 s: un ultimo stato c'è già
	var seen []*progress
	openFileDone = func() {
		// chiamata con il lock preso, come farebbe la pagina durante l'apertura
		s := statusWithin(t, a, 2*time.Second)
		if s["busy"] != "apertura" {
			t.Errorf("busy durante l'apertura: %v", s["busy"])
		}
		p, _ := s["workProgress"].(*progress)
		seen = append(seen, p)
	}
	defer func() { openFileDone = nil }()
	if err := a.Open(dirPw); err != nil {
		t.Fatal(err)
	}
	if len(seen) < 3 {
		t.Fatalf("avanzamento visto %d volte, attese almeno 3", len(seen))
	}
	last := seen[len(seen)-1]
	if last == nil || last.Total < 3 || last.Done != last.Total || last.TotalBytes == 0 {
		t.Fatalf("avanzamento finale: %+v", last)
	}
	if s := statusWithin(t, a, 2*time.Second); s["workProgress"] != (*progress)(nil) {
		t.Fatalf("avanzamento rimasto dopo l'apertura: %v", s["workProgress"])
	}
}
