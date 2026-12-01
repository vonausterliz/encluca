package main

// Ripristino di un NAS nuovo da questo computer (LEGGIMI, "Se il NAS si rompe").
//
// Quando il computer viene abbinato a un NAS nuovo, la sua copia cifrata della cassaforte finisce
// in nas-precedente-<data>/ (vedi Pair). Se il NAS nuovo non ha una cassaforte, la pagina offre
// "Ripristina il NAS da questo computer": si caricano sul NAS i parametri della cassaforte
// (vault-meta.json) e tutti i file cifrati dell'archivio, così come sono. Niente viene decifrato
// e la password non serve. Poi il computer riceve i file dal NAS come un qualunque altro.
//
// Il ripristino si può riprendere: se si interrompe (NAS spento, servizio riavviato), il NAS ha
// già i parametri della stessa cassaforte e i file già caricati si saltano.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

type hubRestoreState struct {
	running bool
	prog    *progress
	err     string
	info    string
}

// hubRestoreSourceLocked: l'archivio da cui si può ripristinare il NAS, o "" (c.mu già preso).
func (c *Client) hubRestoreSourceLocked() string {
	if p := c.cfg.RestoringFrom; p != "" && hasFiles(filepath.Join(p, "mirror")) {
		return p // ripristino interrotto: si riprende
	}
	return c.prevVaultLocked()
}

func (c *Client) hubRestoreStatusLocked() map[string]any {
	r := &c.hubRest
	return map[string]any{
		"available": !r.running && c.hubRestoreSourceLocked() != "",
		"running":   r.running, "progress": r.prog.snapshot(), "error": r.err, "info": r.info,
		"resume": c.cfg.RestoringFrom != "",
	}
}

// RestoreHub avvia in background il ripristino del NAS dalla copia di questo computer.
func (c *Client) RestoreHub() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hubRest.running {
		return errors.New(T("ripristino già in corso"))
	}
	arch := c.hubRestoreSourceLocked()
	if arch == "" {
		return errors.New(T("questo computer non ha una copia della cassaforte da cui ripristinare il NAS"))
	}
	c.cfg.RestoringFrom = arch
	if err := saveJSON(c.cfgPath(), &c.cfg); err != nil {
		return err
	}
	c.hubRest = hubRestoreState{running: true, prog: &progress{}}
	c.log.Printf(T("Ripristino del NAS dalla copia in %s avviato"), arch)
	go c.runHubRestore(arch)
	return nil
}

func (c *Client) runHubRestore(arch string) {
	n, err := c.restoreHub(context.Background(), arch)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hubRest.running = false
	c.hubRest.prog = nil
	if err != nil {
		c.hubRest.err = err.Error()
		c.log.Printf(T("Ripristino del NAS non riuscito: %v (si può riprovare: riprende da dove si è fermato)"), err)
		return
	}
	c.cfg.RestoringFrom = ""
	saveJSON(c.cfgPath(), &c.cfg)
	c.hubRest.info = fmt.Sprintf(T("NAS ripristinato: %d elementi caricati. Gli altri computer, abbinati a questo NAS, riceveranno i file da soli"), n)
	c.log.Print(c.hubRest.info)
	c.kick()
}

// restoreHub carica sul NAS i metadati e la copia cifrata dell'archivio. Restituisce il numero
// di elementi (file e cartelle vuote) caricati o già presenti.
func (c *Client) restoreHub(ctx context.Context, arch string) (int, error) {
	metaB, err := os.ReadFile(filepath.Join(arch, "vault-meta.json"))
	if err != nil {
		return 0, fmt.Errorf(T("mancano i parametri della cassaforte nella copia (%v)"), err)
	}
	var am vaultMeta
	if json.Unmarshal(metaB, &am) != nil || am.Salt == "" {
		return 0, errors.New(T("i parametri della cassaforte nella copia non sono validi"))
	}

	// 1. i parametri della cassaforte: se il NAS li ha già, devono essere gli stessi
	mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	hm, err := c.fetchMeta(mctx)
	if err == nil && hm == nil {
		var resp *http.Response
		resp, err = c.req(mctx, http.MethodPut, "/api/v1/meta", nil, bytes.NewReader(metaB), int64(len(metaB)))
		if err == nil {
			resp.Body.Close()
			writeFileAtomic(c.metaCache(), metaB, 0o600)
		} else if se := (*httpStatusErr)(nil); errors.As(err, &se) && se.Code == http.StatusConflict {
			hm, err = c.fetchMeta(mctx) // creata nel frattempo da un altro computer
		}
	}
	cancel()
	if err != nil {
		return 0, err
	}
	if hm != nil && hm.Salt != am.Salt {
		return 0, errors.New(T("il NAS ha già un'altra cassaforte: il ripristino si fa solo su un NAS nuovo"))
	}

	// 2. l'elenco di file e cartelle vuote della copia
	mirror := filepath.Join(arch, "mirror")
	type item struct {
		rel  string
		dir  bool
		size int64
		mt   int64
	}
	var items []item
	var total int64
	err = filepath.WalkDir(mirror, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == mirror {
			return nil
		}
		rel, _ := filepath.Rel(mirror, p)
		rel = filepath.ToSlash(rel)
		if !validEncPath(rel) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			if ents, err := os.ReadDir(p); err == nil && len(ents) == 0 {
				items = append(items, item{rel: rel, dir: true, mt: info.ModTime().UnixNano()})
			}
			return nil
		}
		items = append(items, item{rel: rel, size: info.Size(), mt: info.ModTime().UnixNano()})
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	// le cartelle vuote non stanno nella copia cifrata ma solo nello stato del computer
	var ast clientState
	if loadJSON(filepath.Join(arch, "state.json"), &ast) == nil {
		for p, fs := range ast.Files {
			if fs.Dir && !fs.Del && validEncPath(p) {
				if _, err := os.Stat(filepath.Join(mirror, filepath.FromSlash(p))); err != nil {
					items = append(items, item{rel: p, dir: true, mt: fs.MTime})
				}
			}
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	c.mu.Lock()
	if c.hubRest.prog != nil {
		c.hubRest.prog.Total, c.hubRest.prog.TotalBytes = len(items), total
	}
	c.mu.Unlock()

	// 3. caricamento: base=0 crea la voce; se esiste già (ripresa) e coincide, si salta
	done := 0
	for _, it := range items {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		q := url.Values{"p": {it.rel}, "base": {"0"}, "mtime": {strconv.FormatInt(it.mt, 10)}}
		var resp *http.Response
		if it.dir {
			q.Set("dir", "1")
			resp, err = c.req(ctx, http.MethodPut, "/api/v1/file", q, nil, -1)
		} else {
			full := filepath.Join(mirror, filepath.FromSlash(it.rel))
			sum, _, herr := hashFile(full)
			if herr != nil {
				return done, herr
			}
			q.Set("sha", sum)
			f, oerr := os.Open(full)
			if oerr != nil {
				return done, oerr
			}
			resp, err = c.req(ctx, http.MethodPut, "/api/v1/file", q, f, it.size)
			f.Close()
			if se := (*httpStatusErr)(nil); errors.As(err, &se) && se.Code == http.StatusConflict {
				var e Entry
				if json.Unmarshal(se.Body, &e) == nil && e.SHA != sum && !e.Del {
					// sul NAS c'è un'altra versione, più recente: resta quella
					c.log.Printf(T("Ripristino: %s è già sul NAS in un'altra versione, lasciata com'è"), it.rel)
				}
				err = nil
			}
		}
		if se := (*httpStatusErr)(nil); errors.As(err, &se) && se.Code == http.StatusConflict {
			err = nil // cartella già presente
		}
		if err != nil {
			return done, fmt.Errorf("%s: %w", it.rel, err)
		}
		if resp != nil {
			resp.Body.Close()
		}
		done++
		c.mu.Lock()
		if c.hubRest.prog != nil {
			c.hubRest.prog.Done++
			c.hubRest.prog.DoneBytes += it.size
		}
		c.mu.Unlock()
	}
	return done, nil
}
