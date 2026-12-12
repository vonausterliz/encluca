package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"time"
)

// Riepilogo che questo computer invia al NAS perché la sua pagina mostri lo stato di tutti i
// computer (vedi devstatus.go). Passa da req, quindi solo da HTTPS verso il NAS abbinato.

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
		Files: num("files"), Pending: num("pending"),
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

// sendStatus invia il riepilogo e restituisce l'intervallo in secondi scelto sul NAS.
func (c *Client) sendStatus(ctx context.Context) (int, error) {
	b, err := json.Marshal(reportFrom(c.Status()))
	if err != nil {
		return 0, err
	}
	// lo stesso tempo massimo di /changes: uno più breve segnerebbe il NAS come non
	// raggiungibile solo perché un trasferimento pesante occupa la rete
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := c.req(ctx, http.MethodPost, "/api/v1/status", nil, bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var out struct {
		Every int `json:"every"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	if !validStatusEvery(out.Every) {
		out.Every = defaultStatusEvery
	}
	return out.Every, nil
}

// statusLoop invia il riepilogo finché il NAS è raggiungibile. Gli errori non finiscono nel
// registro: un NAS non ancora aggiornato risponde 404 e non c'è niente da fare qui.
func (c *Client) statusLoop(ctx context.Context) {
	for {
		wait := 2 * time.Second // NAS non raggiungibile o computer non abbinato: si ricontrolla
		c.mu.Lock()
		ready := c.cfg.Token != "" && c.online && !c.revoked
		c.mu.Unlock()
		if ready {
			every, err := c.sendStatus(ctx)
			var he *httpStatusErr
			if err == nil {
				wait = time.Duration(every) * time.Second
			} else if errors.As(err, &he) {
				wait = time.Minute
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
