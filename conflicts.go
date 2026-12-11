package main

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// conflictRec è un conflitto in attesa di una decisione dell'utente. Resta nello stato
// salvato finché l'utente non sceglie cosa farne: un riavvio non lo fa sparire.
// I percorsi sono quelli cifrati: a cassaforte chiusa sul disco non c'è nessun nome in chiaro.
type conflictRec struct {
	Copy string `json:"copy"` // copia "(conflitto …)": la versione di questo computer
	Orig string `json:"orig"` // il file originale, con la versione arrivata dall'altro dispositivo
	At   int64  `json:"at"`   // unix nano
}

// conflictItem è un conflitto come lo vede la pagina. Copy e Orig sono vuoti a cassaforte chiusa.
type conflictItem struct {
	ID   string    `json:"id"`
	Copy string    `json:"copy"`
	Orig string    `json:"orig"`
	At   time.Time `json:"at"`
}

func (c *Client) conflictItemsLocked() []conflictItem {
	out := make([]conflictItem, 0, len(c.st.Conflicts))
	for _, r := range c.st.Conflicts {
		it := conflictItem{ID: r.Copy, At: time.Unix(0, r.At)}
		if c.cip != nil {
			it.Copy, _ = c.plainRelLocked(r.Copy)
			it.Orig, _ = c.plainRelLocked(r.Orig)
		}
		out = append(out, it)
	}
	return out
}

// azioni possibili su un conflitto
const (
	conflictMine   = "mine"   // la versione di questo computer sostituisce l'originale
	conflictTheirs = "theirs" // si tiene l'originale, la copia viene cancellata
	conflictBoth   = "both"   // restano entrambi i file
)

// ResolveConflict applica la scelta dell'utente su un conflitto. Lavora sui file in chiaro:
// la sincronizzazione normale porta il risultato sul NAS e sugli altri computer, e il NAS
// conserva comunque la versione sostituita o cancellata (Versioni precedenti).
func (c *Client) ResolveConflict(id, action string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := -1
	for k, r := range c.st.Conflicts {
		if r.Copy == id {
			i = k
			break
		}
	}
	if i < 0 {
		return errors.New(T("conflitto non trovato: forse è già stato risolto"))
	}
	rec := c.st.Conflicts[i]
	switch action {
	case conflictBoth:
	case conflictMine, conflictTheirs:
		if c.cip == nil {
			return errors.New(T("apri la cassaforte per scegliere quale versione tenere"))
		}
		copyRel, err := c.plainRelLocked(rec.Copy)
		if err != nil {
			return err
		}
		origRel, err := c.plainRelLocked(rec.Orig)
		if err != nil {
			return err
		}
		copyFull := filepath.Join(c.cfg.WorkDir, filepath.FromSlash(copyRel))
		origFull := filepath.Join(c.cfg.WorkDir, filepath.FromSlash(origRel))
		if action == conflictMine {
			if err := os.MkdirAll(filepath.Dir(origFull), 0o700); err != nil {
				return err
			}
			if err := os.Rename(copyFull, origFull); err != nil {
				if os.IsNotExist(err) {
					return errors.New(T("la copia di conflitto non c'è più: scegli «Tienile entrambe» per chiudere l'avviso"))
				}
				return err
			}
			// la copia ha la sua data di modifica: con la stessa dimensione la scansione
			// rapida (dimensione e data) potrebbe non accorgersi della sostituzione
			if st := c.st.Files[rec.Orig]; st != nil {
				st.Plain = nil
			}
		} else if err := os.Remove(copyFull); err != nil && !os.IsNotExist(err) {
			return err
		}
		c.scanLocked(false)
		c.kick()
	default:
		return errors.New("azione non valida")
	}
	c.st.Conflicts = append(c.st.Conflicts[:i], c.st.Conflicts[i+1:]...)
	c.saveState()
	return nil
}
