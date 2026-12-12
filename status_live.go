package main

import (
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// liveStatus fa sì che la pagina abbia sempre una risposta. Apertura e chiusura di una
// cassaforte grande tengono c.mu per minuti (decifrano o cancellano tutti i file): in
// quel tempo Status risponde con l'ultimo stato completo, più l'operazione in corso e
// il suo avanzamento, che stanno sotto un lock proprio e restano sempre leggibili.
type liveStatus struct {
	mu   sync.Mutex
	busy string         // copia di c.busy
	work *progress      // avanzamento di apertura (nil se ferma)
	last map[string]any // ultimo Status completo
	// wake sveglia statusLoop quando comincia o finisce un'operazione (nil se non è avviato)
	wake chan struct{}

	// byte del file in corso, già scaricati o inviati: entrano subito nell'avanzamento,
	// così un file grande non lascia la barra (e il tempo stimato) fermi fino alla fine
	recvFly, sendFly atomic.Int64
}

// flyReader conta i byte letti in n.
type flyReader struct {
	r io.Reader
	n *atomic.Int64
}

func (f flyReader) Read(p []byte) (int, error) {
	k, err := f.r.Read(p)
	f.n.Add(int64(k))
	return k, err
}

// withFly restituisce una copia di p con i byte in corso aggiunti (al massimo il totale).
func withFly(p *progress, fly int64) *progress {
	if p == nil {
		return nil
	}
	q := *p
	q.DoneBytes = min(q.DoneBytes+fly, max(q.TotalBytes, q.DoneBytes))
	return &q
}

// addFly restituisce una copia di s con i byte in corso nell'avanzamento: l'ultimo stato
// salvato resta senza, così non li accumula.
func (c *Client) addFly(s map[string]any) map[string]any {
	out := make(map[string]any, len(s))
	for k, v := range s {
		out[k] = v
	}
	if p, ok := s["recvProgress"].(*progress); ok {
		out["recvProgress"] = withFly(p, c.live.recvFly.Load())
	}
	if p, ok := s["sendProgress"].(*progress); ok {
		out["sendProgress"] = withFly(p, c.live.sendFly.Load())
	}
	return out
}

// statusLockWait è quanto Status aspetta c.mu prima di rispondere con l'ultimo stato.
const statusLockWait = 500 * time.Millisecond

// openFileDone, se impostata (solo nei test), gira in Open dopo ogni file decifrato, con il lock preso.
var openFileDone func()

// setBusyLocked imposta l'operazione in corso (chiamare con c.mu preso).
func (c *Client) setBusyLocked(b string) {
	c.busy = b
	c.live.mu.Lock()
	c.live.busy = b
	select {
	case c.live.wake <- struct{}{}:
	default:
	}
	c.live.mu.Unlock()
}

func (c *Client) setWorkProgress(p *progress) {
	c.live.mu.Lock()
	c.live.work = p
	c.live.mu.Unlock()
}

func (c *Client) workFileDone(size int64) {
	c.live.mu.Lock()
	if c.live.work != nil {
		c.live.work.Done++
		c.live.work.DoneBytes += size
	}
	c.live.mu.Unlock()
}

// Status restituisce lo stato per l'interfaccia, senza mai restare bloccato a lungo.
func (c *Client) Status() map[string]any {
	deadline := time.Now().Add(statusLockWait)
	for !c.mu.TryLock() {
		if time.Now().After(deadline) {
			if s := c.staleStatus(); s != nil {
				return s
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	s := c.statusLocked()
	c.mu.Unlock()
	c.live.mu.Lock()
	s["workProgress"] = c.live.work.snapshot()
	c.live.last = s
	c.live.mu.Unlock()
	return c.addFly(s)
}

// staleStatus è l'ultimo stato completo aggiornato con l'operazione in corso, o nil se
// non c'è ancora un ultimo stato.
func (c *Client) staleStatus() map[string]any {
	c.live.mu.Lock()
	defer c.live.mu.Unlock()
	if c.live.last == nil {
		return nil
	}
	s := make(map[string]any, len(c.live.last)+1)
	for k, v := range c.live.last {
		s[k] = v
	}
	s["busy"] = c.live.busy
	s["workProgress"] = c.live.work.snapshot()
	s["log"] = c.log.Lines()
	s["stale"] = true
	return c.addFly(s)
}
