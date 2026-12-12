package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"time"
)

// Riepilogo che questo computer invia al NAS perché la sua pagina mostri lo stato di tutti i
// computer (vedi devstatus.go). Usa le stesse richieste della sincronizzazione (hubRequest e
// c.hc): solo HTTPS, con il certificato del NAS abbinato verificato.

// reportFrom ricava il riepilogo dallo stato dell'interfaccia (Client.Status). Conta e basta:
// i nomi dei file, i percorsi e i testi degli errori non devono arrivare al NAS.
func reportFrom(s map[string]any) deviceReport {
	num := func(k string) int { n, _ := s[k].(int); return n }
	count := func(k string) int {
		if v := reflect.ValueOf(s[k]); v.Kind() == reflect.Slice {
			return v.Len()
		}
		return 0
	}
	r := deviceReport{
		Files: num("files"), Pending: num("sendable"),
		Conflicts:   num("deferredConflicts") + count("conflicts"),
		Problems:    count("problems") + count("renames"),
		HeldDeletes: num("massDelete") + num("massRecvDelete"),
	}
	r.Seq, _ = s["seq"].(int64)
	r.Open, _ = s["open"].(bool)
	r.Busy, _ = s["busy"].(string)
	r.Send, _ = s["sendProgress"].(*progress)
	r.Recv, _ = s["recvProgress"].(*progress)
	return r
}

// hubLink è quello che serve per inviare un riepilogo senza c.mu: apertura e chiusura di una
// cassaforte grande lo tengono per minuti, e proprio allora il NAS deve sapere cosa succede.
type hubLink struct {
	base, tok, ca string
	ready         bool // abbinato, NAS raggiungibile, non revocato
}

// hubLink legge il collegamento attuale, o restituisce prev se c.mu resta occupato.
func (c *Client) hubLink(prev hubLink) hubLink {
	for end := time.Now().Add(statusLockWait); !c.mu.TryLock(); time.Sleep(25 * time.Millisecond) {
		if time.Now().After(end) {
			return prev
		}
	}
	defer c.mu.Unlock()
	return hubLink{c.cfg.HubURL, c.cfg.Token, c.cfg.CAFingerprint, c.cfg.Token != "" && c.online && !c.revoked}
}

// sendReport invia il riepilogo e restituisce l'intervallo in secondi scelto sul NAS. Non passa
// da req, che prende c.mu: di conseguenza un invio fallito non cambia lo stato di connessione
// di questo computer, che resta deciso dalla sincronizzazione.
func (c *Client) sendReport(ctx context.Context, l hubLink, rep deviceReport) (int, error) {
	b, err := json.Marshal(rep)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := hubRequest(ctx, http.MethodPost, l.base, l.tok, l.ca, "/api/v1/status", nil, bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return 0, err
	}
	resp, err := c.hc.Do(r)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode >= 300 {
		return 0, &httpStatusErr{resp.StatusCode, body}
	}
	var out struct {
		Every int `json:"every"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, err
	}
	if !validStatusEvery(out.Every) {
		out.Every = defaultStatusEvery
	}
	return out.Every, nil
}

// reportWait è l'attesa fino al prossimo riepilogo. Durante apertura e chiusura /changes è
// fermo: il riepilogo è l'unico contatto e deve restare ben sotto deviceOnlineWindow.
func reportWait(every int, busy string) time.Duration {
	d := time.Duration(every) * time.Second
	if busy != "" {
		d = min(d, 30*time.Second)
	}
	return d
}

// statusLoop invia il riepilogo finché il NAS è raggiungibile, e subito quando comincia o
// finisce un'apertura o una chiusura. Gli errori non finiscono nel registro: un NAS non ancora
// aggiornato risponde 404 e non c'è niente da fare qui.
func (c *Client) statusLoop(ctx context.Context) {
	wake := make(chan struct{}, 1)
	c.live.mu.Lock()
	c.live.wake = wake
	c.live.mu.Unlock()
	var link hubLink
	for {
		wait := 2 * time.Second // NAS non raggiungibile o computer non abbinato: si ricontrolla
		if link = c.hubLink(link); link.ready {
			rep := reportFrom(c.Status())
			every, err := c.sendReport(ctx, link, rep)
			var he *httpStatusErr
			if err == nil {
				wait = reportWait(every, rep.Busy)
			} else if errors.As(err, &he) {
				wait = time.Minute
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(wait):
		}
	}
}

// shutdownVault è l'arresto ordinato del servizio: chiude la cassaforte, se aperta, e lo dice
// al NAS (statusLoop è già fermo), altrimenti resterebbe "aperta" fino alla prossima accensione.
func (c *Client) shutdownVault() {
	c.mu.Lock()
	open := c.cip != nil
	c.mu.Unlock()
	if !open {
		return
	}
	c.log.Print(T("Arresto del servizio: chiudo la cassaforte"))
	if err := c.Close(); err != nil {
		c.log.Printf(T("Chiusura all'arresto non riuscita: %v"), err)
	}
	// non si guarda l.ready: l'arresto interrompe le richieste in corso, e per req un'interruzione
	// vale come NAS non raggiungibile. Se lo è davvero si perdono al massimo 3 secondi.
	if l := c.hubLink(hubLink{}); l.tok != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		c.sendReport(ctx, l, reportFrom(c.Status()))
	}
}
