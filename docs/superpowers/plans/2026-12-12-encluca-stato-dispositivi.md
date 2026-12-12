# Stato dei dispositivi nella pagina del NAS: piano

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** la pagina del NAS mostra per ogni PC se è connesso, quanti file ha e cosa sincronizza.

**Architecture:** ogni PC invia un riepilogo numerico a `POST /api/v1/status`, sul canale HTTPS esistente. Il NAS lo tiene nel `Device`, calcola connessione e stato in Go e li aggiunge a `/admin/api/status`; `web/hub.html` li mostra soltanto. L'intervallo è nella configurazione del NAS e torna ai PC nella risposta.

**Tech Stack:** Go (solo libreria standard), HTML/JS senza framework.

**Spec:** `docs/superpowers/specs/2026-12-12-encluca-stato-dispositivi-design.md`

## Global Constraints

- Solo numeri e stati nel riepilogo: mai nomi di file, percorsi o testi di errore.
- Invio solo tramite `Client.req` (HTTPS, certificato verificato, token).
- Intervallo: predefinito 10 s; ammessi solo 5, 10, 30, 60, 300 s.
- Connesso = contatto autenticato negli ultimi 90 s, orologio del NAS.
- Nessuna scrittura su disco in più per i riepiloghi. `protoVersion` e `minClientVersion` invariati.
- Testi in italiano e inglese (`i18n.go` per Go, dizionario in `web/hub.html` per la pagina). Commenti in italiano.
- `client.go`, `inuse.go` e `inuse_test.go` hanno modifiche dell'utente non salvate in git: non vanno annullate né incluse nei commit. Per `client.go` preparare solo i propri blocchi (`git diff client.go`, togliere gli altri blocchi dalla patch, `git apply --cached`) e controllare con `git diff --cached`.
- Lavorare nel ramo `stato-dispositivi`. Pubblicazione della versione esclusa dal piano.

## Review Focus

- Riepilogo malformato, enorme o con numeri negativi: 400, e resta il riepilogo precedente (Task 1).
- Dispositivo revocato che continua a inviare: 401 e non ricompare nella pagina (Task 1).
- NAS riavviato con un PC spento: si vede ancora l'ultimo stato noto (Task 1).
- NAS non aggiornato (404): il PC resta connesso e il registro non si riempie di errori (Task 2).
- Nome del PC con HTML: mostrato come testo, mai interpretato (Task 3).

---

### Task 1: il NAS riceve, conserva ed espone lo stato

**Files:**
- Create: `devstatus.go` (tipi, validazione, calcolo dello stato, gestori HTTP), `devstatus_test.go`
- Modify: `hub.go` (`Device`, `hubConfig`, `deviceAuth`, `apiChanges`, `adminStatus`, `handler`)

**Interfaces:**
- Produces:

```go
type deviceReport struct {
	Seq           int64     `json:"seq"`
	Files         int       `json:"files"`
	Pending       int       `json:"pending"`
	Conflicts     int       `json:"conflicts"`
	Problems      int       `json:"problems"`
	HeldDeletes   int       `json:"heldDeletes"` // eliminazioni in attesa di conferma, nei due versi
	Open          bool      `json:"open"`
	Busy          string    `json:"busy,omitempty"` // "" | "apertura" | "chiusura"
	Send          *progress `json:"send,omitempty"`
	Recv          *progress `json:"recv,omitempty"`
}
const deviceOnlineWindow = 90 * time.Second
const defaultStatusEvery = 10
func validStatusEvery(sec int) bool
func (r *deviceReport) valid() bool
func (h *Hub) statusEveryLocked() int
func (h *Hub) deviceViewLocked(d *Device, now time.Time) map[string]any
func (h *Hub) apiDeviceStatus(w http.ResponseWriter, r *http.Request, d *Device)
func (h *Hub) adminStatusEvery(w http.ResponseWriter, r *http.Request)
```

- `Device`: campi salvati `Report *deviceReport` (`report,omitempty`) e `ReportAt time.Time` (`reportAt,omitempty`); campi solo in memoria `seen time.Time` (aggiornato da `deviceAuth` a ogni richiesta) e `seq int64` (l'ultimo valore arrivato, dal `since` di `/changes` o dal riepilogo).
- `hubConfig.StatusEvery int` (`statusEvery,omitempty`; 0 = predefinito).
- `POST /api/v1/status` (con `withDevice`): corpo `deviceReport`, massimo 4 KiB; risponde `{"every": <secondi>}`. 405 per altri metodi, 400 con `T("dati non validi")`.
- `POST /admin/api/status-every` (con `withAdmin`): corpo `{"Seconds": n}`; 400 se non ammesso.
- `/admin/api/status`: in più `statusEvery`; ogni dispositivo ha in più `connected` (bool), `seenAgo` (secondi dall'ultimo contatto), `state`, `behind` (voci con `Seq` maggiore di quella del PC) e, se c'è un riepilogo, `report` e `reportAgo` (secondi).
- `state`, prima condizione vera: `unknown` (nessun riepilogo), `offline` (non connesso), `opening`/`closing` (`Busy`), `waiting` (`HeldDeletes > 0`), `receiving` (`Recv` presente o `behind > 0`), `sending` (`Send` presente o `Pending > 0`), `aligned`.

- [ ] **Step 1: scrivere i test in `devstatus_test.go`**, con `newTestEnv`, `deviceToken`, `apiCall` e `adminClient`:
  - `TestDeviceStatusStored`: POST con `files:7, pending:2, open:true` → 200 e `every` 10; in `/admin/api/status` il dispositivo ha `connected` true, `state` `sending`, `report.files` 7.
  - `TestDeviceStatusRejectsBadData`: dopo un riepilogo valido, corpo non JSON, `files:-1`, `send.doneBytes:-1`, `busy:"<b>"` e corpo oltre 4 KiB → 400 e `report.files` invariato; GET → 405; senza token → 401.
  - `TestDeviceStatusRevoked`: dispositivo tolto con `DELETE /admin/api/devices` → POST 401, assente dalla pagina.
  - `TestDeviceState`: tabella su `deviceViewLocked` con un caso per ogni `state`, più precedenza (`Busy` e `Pending` insieme → `opening`); contatto di 89 s fa → connesso, di 91 s fa → `offline` con `report` ancora presente.
  - `TestDeviceSeenByOldClient`: solo `GET /api/v1/changes?since=0` → `connected` true, `state` `unknown`, nessun `report`.
  - `TestDeviceStatusSurvivesRestart`: riepilogo, `LastSeen` e `seen` portati indietro di 2 minuti, una nuova richiesta (che salva), poi `newHub` sulla stessa cartella → `report.files` conservato.
  - `TestDeviceStatusNoExtraWrites`: 20 riepiloghi di seguito entro il minuto → contenuto del file `h.cfgPath()` identico dopo il primo e dopo l'ultimo.
  - `TestStatusEvery`: 30 → 200, la risposta al riepilogo diventa `every` 30 e il valore resta dopo `newHub`; 0, 7, 86400 → 400; senza accesso amministratore → 401.
- [ ] **Step 2:** `go test -run 'TestDevice|TestStatusEvery' .` → FAIL, simboli mancanti.
- [ ] **Step 3: implementare.** I valori di `Report` si sostituiscono sempre con un puntatore nuovo sotto `h.mu`, mai modificati sul posto; `adminStatus` chiama `deviceViewLocked` e vi aggiunge i campi che espone già oggi.
- [ ] **Step 4:** stesso comando con `-race` → PASS.
- [ ] **Step 5: commit** di `devstatus.go`, `devstatus_test.go`, `hub.go` e dei due documenti: `feat: il NAS riceve e conserva lo stato di ogni computer`.

### Task 2: il PC invia il riepilogo

**Files:**
- Create: `devreport.go`, `devreport_test.go`
- Modify: `client.go` (`statusLocked`: aggiungere `"seq": c.st.Seq`; `run`: aggiungere `c.statusLoop`)

**Interfaces:**
- Consumes: `deviceReport`, `defaultStatusEvery`, `validStatusEvery`.
- Produces:

```go
func reportFrom(s map[string]any) deviceReport // s = Client.Status()
func (c *Client) sendStatus(ctx context.Context) (every int, err error)
func (c *Client) statusLoop(ctx context.Context)
```

- `Conflicts` = `deferredConflicts` + numero di `conflicts`; `Problems` = numero di `problems` + numero di `renames`; `HeldDeletes` = `massDelete` + `massRecvDelete`.
- `statusLoop` invia solo se il PC è abbinato, `online` e non revocato; altrimenti ricontrolla dopo 2 s. Dopo un invio riuscito aspetta `every` (se ammesso, altrimenti il predefinito); dopo un errore 60 s, senza scrivere nel registro. Timeout dell'invio 60 s, come `/changes`: un timeout più breve segnerebbe il NAS come non raggiungibile durante un trasferimento pesante.

- [ ] **Step 1: scrivere i test in `devreport_test.go`:**
  - `TestClientReportsStatus`: `openClient`, un file scritto e sincronizzato → `waitFor` finché il NAS ha per quel PC `files` 1, `pending` 0, `open` true e `state` `aligned`.
  - `TestReportHasNoNames`: stato con un problema, un nome da rinominare e un conflitto chiamati `segreto.txt` → il JSON di `reportFrom` non contiene `segreto` e i conteggi sono giusti.
  - `TestReportWhileLocked`: con `c.mu` occupato e `setBusyLocked("chiusura")`, `reportFrom(c.Status())` ha `Busy` `chiusura` entro 2 s.
  - `TestReportOldHub`: `env.notFound = "/api/v1/status"` impostato prima di creare il client → `sendStatus` restituisce un errore 404, `c.online` resta true, `lastErr` vuoto e il registro non cambia.
  - `TestReportRefusesPlainHTTP`: `HubURL` con `http://` verso un server di prova → errore e zero richieste ricevute dal server.
- [ ] **Step 2:** `go test -run 'TestClientReports|TestReport' .` → FAIL.
- [ ] **Step 3: implementare** i tre elementi e le due righe in `client.go`.
- [ ] **Step 4:** stesso comando con `-race` → PASS; poi `go test ./...` e `go vet ./...` → tutto verde.
- [ ] **Step 5: commit** con i soli blocchi propri di `client.go`: `feat: ogni computer comunica il proprio stato al NAS`.

### Task 3: scheda "Dispositivi"

**Files:**
- Modify: `web/hub.html` (tabella, `refresh`, dizionario inglese), `LEGGIMI.md` (sezione sulla pagina *Dispositivi*), `README.md` (tabella dei file)

**Interfaces:**
- Consumes: i campi di `/admin/api/status` e `POST /admin/api/status-every` del Task 1.

- [ ] **Step 1: tabella** con colonne Nome, Connessione, File, Stato e pulsante Revoca:
  - Connessione: `Connesso` o `Non connesso` con l'ultimo contatto da `seenAgo`, non dall'orologio del browser; restano versione, `Da aggiornare` e CA.
  - File: `{d} di {n} file` se `files` non supera il totale del NAS, altrimenti `{n} file`.
  - Stato: `Allineato`, `In invio`, `In ricezione` (con `progHTML` se c'è un avanzamento, altrimenti il numero di file), `In attesa di conferma sul computer`, `Apertura in corso`, `Chiusura in corso`; poi conflitti, problemi e `Cassaforte aperta`/`Cassaforte chiusa`.
  - `offline`: stessi dati preceduti da `Ultimo stato noto`. `unknown`: `Stato disponibile dopo l'aggiornamento di encluca su quel computer`.
  - Tutti i valori ricevuti entrano con `textContent`.
- [ ] **Step 2: menu "Aggiorna lo stato ogni"** nella stessa scheda, con 5 s, 10 s, 30 s, 1 min, 5 min; al cambio chiama `status-every`. `refresh` non lo modifica mentre ha il focus. Nota sotto: `I computer ricevono il nuovo intervallo al prossimo invio.`
- [ ] **Step 3: traduzioni inglesi** di tutti i testi nuovi e aggiornamento di `LEGGIMI.md` e `README.md`.
- [ ] **Step 4: verifica in Chrome** con un hub di prova in una cartella temporanea e dispositivi in ogni stato, uno dei quali chiamato `<img src=x onerror=alert(1)>`: schermate in italiano e inglese, larghe e a 400 px, console senza errori, nome mostrato come testo, intervallo conservato dopo il ricaricamento. I client di prova si avviano con `ENCLUCA_NO_TRAY=1`.
- [ ] **Step 5:** `go test ./...` → PASS; commit: `feat: stato dei computer nella pagina del NAS`.
