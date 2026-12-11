package main

import (
	"sync"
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
	return s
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
	return s
}
