package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"encluca/internal/rcrypt"
)

const (
	readmeName   = "LEGGIMI - CASSAFORTE APERTA.txt"
	tmpPrefix    = ".encluca-tmp-"
	checkPlain   = rcrypt.CheckPlain
	scanInterval = 2 * time.Second
)

const readmeText = `QUESTA CARTELLA CONTIENE I TUOI FILE DECRIPTATI (IN CHIARO).

È stata creata da Encluca quando hai aperto la cassaforte.
Ogni modifica che fai qui viene cifrata e inviata al NAS entro pochi secondi
(oppure appena il NAS torna raggiungibile).

Quando hai finito, chiudi la cassaforte da Encluca (http://127.0.0.1:8484):
la cartella verrà cancellata e sul disco resteranno solo dati cifrati.

Questo file non viene sincronizzato.
`

type vaultMeta struct {
	V       int    `json:"v"`
	Salt    string `json:"salt"`
	Check   string `json:"check"`
	Created string `json:"created"`
	Format  string `json:"format"`
}

type clientConfig struct {
	HubURL      string `json:"hubUrl"`
	Token       string `json:"token"`
	Fingerprint string `json:"fingerprint"`
	DeviceName  string `json:"deviceName"`
	WorkDir     string `json:"workDir"`
	Lang        string `json:"lang,omitempty"`       // lingua dell'interfaccia e dei messaggi: "it" | "en"
	AutoUpdate  *bool  `json:"autoUpdate,omitempty"` // nil = attivo (config 0.1.x)
	// CAFingerprint: impronta della CA del NAS, ricevuta sul canale già verificato (vedi ca.go)
	CAFingerprint string `json:"caFingerprint,omitempty"`
	// AutoCloseMin: minuti senza modifiche prima della chiusura automatica (nil = 30, 0 = mai)
	AutoCloseMin *int `json:"autoCloseMin,omitempty"`
	// soglie degli avvisi in ore (nil = predefinita, 0 = avviso disattivato): vedi alerts.go
	AlertOfflineHours *int `json:"alertOfflineHours,omitempty"`
	AlertBackupHours  *int `json:"alertBackupHours,omitempty"`
	// CloseOnLock: chiusura al blocco dello schermo o alla sospensione (nil = attiva)
	CloseOnLock *bool `json:"closeOnLock,omitempty"`
	// PrevVault: archivio (nas-precedente-…) con la copia cifrata completa della cassaforte del
	// NAS precedente. Finché il NAS attuale non ha una cassaforte, la pagina avvisa e "Crea la
	// cassaforte" chiede conferma: quella copia può ripopolare un NAS nuovo (LEGGIMI).
	PrevVault string `json:"prevVault,omitempty"`
	// RestoringFrom: archivio da cui è in corso (o si è interrotto) il ripristino del NAS
	// (hubrestore.go). Si azzera quando il ripristino finisce.
	RestoringFrom string `json:"restoringFrom,omitempty"`
	// copia su disco esterno (extcopy.go): ultima cartella scelta e ultima copia riuscita
	ExtCopyDir string    `json:"extCopyDir,omitempty"`
	ExtCopyAt  time.Time `json:"extCopyAt,omitempty"`
	// TrayAutostart: l'avvio automatico dell'icona è già stato creato (non si ricrea)
	TrayAutostart bool `json:"trayAutostart,omitempty"`
	// TrayOff: l'utente non vuole l'icona nella barra (il servizio non la avvia)
	TrayOff bool `json:"trayOff,omitempty"`
}

type plainSnap struct {
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
	Hash  string `json:"hash"`
}

type fstate struct {
	Rev      int64      `json:"rev"`
	SHA      string     `json:"sha,omitempty"`
	Size     int64      `json:"size,omitempty"`
	MTime    int64      `json:"mtime,omitempty"`
	Del      bool       `json:"del,omitempty"`
	Pending  string     `json:"pending,omitempty"`  // "" | "put" | "del"
	Conflict int64      `json:"conflict,omitempty"` // revisione remota in conflitto, da risolvere a cassaforte aperta
	Plain    *plainSnap `json:"plain,omitempty"`
	// Dir: cartella vuota. Per le cartelle Plain è &plainSnap{} se la cartella esiste nella
	// cartella aperta e nil se no (come per i file non materializzati).
	Dir bool `json:"dir,omitempty"`
}

type clientState struct {
	Seq   int64              `json:"seq"`
	Open  bool               `json:"open"`
	Files map[string]*fstate `json:"files"`
	// Conflicts: conflitti in attesa di una decisione dell'utente (vedi conflicts.go)
	Conflicts []conflictRec `json:"conflicts,omitempty"`
}

type Client struct {
	dir   string
	log   *ringLog
	mu    sync.Mutex
	live  liveStatus // leggibile anche mentre mu è occupato (vedi status_live.go)
	myDev string     // ID di questo computer sul NAS (dalle risposte del NAS; "" = non ancora noto)
	// syncMu serializza syncEntry: pull e risoluzione dei conflitti differiti non devono
	// allineare lo stesso file in parallelo (si otterrebbero copie di conflitto doppie)
	syncMu sync.Mutex
	cfg    clientConfig
	st     clientState
	cip    *rcrypt.Cipher
	hc     *http.Client
	wake   chan struct{}

	online  bool
	revoked bool
	// hubGen cambia quando Pair passa a un altro NAS e azzera lo stato: una risposta del NAS
	// precedente arrivata dopo (attesa lunga di /changes) va scartata, altrimenti il suo seq
	// finirebbe nello stato nuovo e il client salterebbe dei file del NAS nuovo
	hubGen uint64
	// pullAbort interrompe la richiesta /changes in corso (cambio di NAS: si riparte subito)
	pullAbort context.CancelFunc
	lastErr   string
	lastSync  time.Time
	problems  map[string]string
	renames   map[string]string // elemento troppo lungo (percorso relativo) -> nome suggerito
	sendProg  *progress         // invio in corso (nil se fermo)
	recvProg  *progress         // ricezione in corso (nil se ferma)
	encCache  map[string]string
	massDel   int // eliminazioni bloccate in attesa di conferma
	allowDel  bool
	// eliminazioni in arrivo dal NAS sospese in attesa di conferma (cancellazione di massa
	// fatta su un altro dispositivo: potrebbe essere un errore o un ransomware)
	massRecvDel  int
	allowRecvDel bool
	recentDels   []time.Time // eliminazioni ricevute di recente (finestra di recvDelWindow)
	busy         string
	pullReset    chan struct{}

	hubProtoOK bool // l'ultima risposta del NAS dichiarava il protocollo 2: si può scrivere

	// certificati accettati dal NAS, letti a ogni connessione (vedi verifyHubConn): un mutex a
	// parte perché la verifica gira durante la connessione e non deve aspettare c.mu
	pinMu   sync.Mutex
	pinLeaf string // impronta del certificato autofirmato dell'hub
	pinCA   string // impronta della CA dell'hub ("" = non ancora ricevuta)

	// dischi che non distinguono maiuscole e minuscole (macOS, Windows): vedi casefold.go
	caseFold bool
	fold     map[string]string // nome in minuscolo -> voce presente nella cartella aperta
	clash    map[string]string // voce non mostrata qui perché coincide con un'altra -> nome

	upd      *updater      // nil se l'aggiornamento automatico non è disponibile
	updating bool          // installazione in corso: la cassaforte non si apre
	restart  chan struct{} // segnala a runClient di riavviare il servizio

	// avvisi (alerts.go)
	offlineSince time.Time   // primo tentativo fallito dell'interruzione in corso (zero se raggiungibile)
	incompat     string      // il NAS risponde ma le versioni non sono compatibili (motivo)
	hubVersion   string      // versione di encluca dichiarata dal NAS ("" = sconosciuta: hub < 0.2.12)
	backup       *backupInfo // stato del backup Drive dal NAS (nil = sconosciuto o hub senza l'API)
	updatedTo    string      // versione installata dall'ultimo aggiornamento automatico
	updatedAt    time.Time

	hubRest hubRestoreState // ripristino del NAS da questo computer (hubrestore.go)
	extCopy extCopyState    // copia su disco esterno (extcopy.go)

	loops sync.WaitGroup // cicli in background avviati da run (i test li aspettano prima di pulire)

	// chiusura automatica (autoclose.go)
	lastActivity  time.Time // ultima modifica locale vista dalla scansione (o apertura, o "Rimanda")
	autoCloseErr  string    // motivo dell'ultima chiusura automatica non riuscita
	autoCloseNext time.Time // prima di questo istante non si ritenta
}

func (c *Client) cfgPath() string   { return filepath.Join(c.dir, "config.json") }
func (c *Client) statePath() string { return filepath.Join(c.dir, "state.json") }
func (c *Client) metaCache() string { return filepath.Join(c.dir, "vault-meta.json") }
func (c *Client) mirrorDir() string { return filepath.Join(c.dir, "mirror") }
func (c *Client) tmpDir() string    { return filepath.Join(c.dir, "tmp") }

// mirrorPath è il file cifrato di enc nella copia locale. Un percorso non valido (che il NAS
// non dovrebbe mai mandare: syncEntry lo scarta prima) finisce su un nome che nessun file
// cifrato può avere, così nessuna operazione esce mai dalla cartella mirror.
func (c *Client) mirrorPath(enc string) string {
	if !validEncPath(enc) {
		return filepath.Join(c.mirrorDir(), "_invalid")
	}
	return filepath.Join(c.mirrorDir(), filepath.FromSlash(enc))
}

func newClient(dir string) (*Client, error) {
	c := &Client{dir: dir, wake: make(chan struct{}, 1), pullReset: make(chan struct{}, 1), restart: make(chan struct{}, 1), problems: map[string]string{}, encCache: map[string]string{}, renames: map[string]string{}, fold: map[string]string{}, clash: map[string]string{}}
	for _, d := range []string{dir, c.mirrorDir(), c.tmpDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	c.log = newRingLog(filepath.Join(dir, "encluca.log"), 300)
	if ents, err := os.ReadDir(c.tmpDir()); err == nil {
		for _, e := range ents {
			os.Remove(filepath.Join(c.tmpDir(), e.Name()))
		}
	}
	if err := loadJSON(c.cfgPath(), &c.cfg); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if c.cfg.WorkDir == "" {
		c.cfg.WorkDir = defaultWorkDir()
	}
	setLang(c.cfg.Lang)
	if c.cfg.DeviceName == "" {
		c.cfg.DeviceName, _ = os.Hostname()
	}
	if err := loadJSON(c.statePath(), &c.st); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if c.st.Files == nil {
		c.st.Files = map[string]*fstate{}
	}
	c.setupHTTP()
	return c, nil
}

func (c *Client) setupHTTP() {
	c.setPins(c.cfg.Fingerprint, c.cfg.CAFingerprint)
	c.hc = &http.Client{
		Timeout: 0,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			TLSHandshakeTimeout: 15 * time.Second,
			IdleConnTimeout:     90 * time.Second,
			TLSClientConfig: &tls.Config{
				// Il certificato dell'hub non è firmato da un'autorità pubblica: lo verifichiamo noi
				// (vedi verifyHubConn). Nessun altro server viene accettato.
				InsecureSkipVerify: true,
				VerifyConnection:   c.verifyHubConn,
			},
		},
	}
}

func (c *Client) setPins(leaf, ca string) {
	c.pinMu.Lock()
	c.pinLeaf, c.pinCA = leaf, ca
	c.pinMu.Unlock()
}

// verifyHubConn accetta il NAS in due casi:
//   - presenta il certificato autofirmato la cui impronta è arrivata con il codice di abbinamento;
//   - presenta un certificato firmato dalla CA del NAS, la cui impronta è arrivata con il codice
//     di abbinamento o, per i computer già abbinati, dal NAS stesso su una connessione già verificata.
//
// Il nome nel certificato non si controlla: conta chi l'ha firmato, e la chiave della CA sta
// solo sul NAS. Così il certificato del server può essere rinnovato senza riabbinare nessuno.
func (c *Client) verifyHubConn(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New(T("nessun certificato dal NAS"))
	}
	c.pinMu.Lock()
	leafPin, caPin := c.pinLeaf, c.pinCA
	c.pinMu.Unlock()
	leaf := cs.PeerCertificates[0]
	if leafPin != "" && certFingerprint(leaf.Raw) == leafPin {
		return nil
	}
	if caPin != "" {
		for _, pc := range cs.PeerCertificates[1:] {
			if certFingerprint(pc.Raw) != caPin {
				continue
			}
			roots := x509.NewCertPool()
			roots.AddCert(pc)
			if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
				return nil
			}
		}
	}
	return errors.New(T("il certificato del NAS non corrisponde a quello abbinato"))
}

// validFingerprint: 64 cifre esadecimali minuscole (sha256).
func validFingerprint(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, ch := range s {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

func (c *Client) saveState() {
	if err := saveJSON(c.statePath(), &c.st); err != nil {
		c.log.Printf(T("ERRORE salvataggio stato: %v"), err)
	}
}

func (c *Client) paired() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg.Token != "" && !c.revoked
}

func (c *Client) kick() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// ---------- HTTP verso l'hub ----------

type httpStatusErr struct {
	Code int
	Body []byte
}

func (e *httpStatusErr) Error() string {
	return fmt.Sprintf("NAS HTTP %d: %s", e.Code, strings.TrimSpace(string(e.Body)))
}

// checkHubURL: l'identità del NAS si verifica solo dentro TLS (verifyHubConn). Un hubUrl
// http:// scritto a mano in config.json la scavalcherebbe e manderebbe il token in chiaro:
// nessuna richiesta parte verso un indirizzo che non sia https://.
func checkHubURL(base string) error {
	if base != "" && !strings.HasPrefix(base, "https://") {
		return errors.New(T("indirizzo del NAS non sicuro (deve iniziare con https://): abbina di nuovo questo computer"))
	}
	return nil
}

// hubRequest prepara una richiesta al NAS: solo https://, con il token e le versioni.
func hubRequest(ctx context.Context, method, base, tok, knownCA, p string, q url.Values, body io.Reader, size int64) (*http.Request, error) {
	if err := checkHubURL(base); err != nil {
		return nil, err
	}
	u := strings.TrimRight(base, "/") + p
	if q != nil {
		u += "?" + q.Encode()
	}
	r, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if size >= 0 && body != nil {
		r.ContentLength = size
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("X-Encluca-Proto", strconv.Itoa(protoVersion))
	r.Header.Set("X-Encluca-Version", Version)
	if knownCA != "" {
		r.Header.Set("X-Encluca-CA", knownCA) // il NAS sa così che questo computer è pronto per il nuovo certificato
	}
	return r, nil
}

func (c *Client) req(ctx context.Context, method, p string, q url.Values, body io.Reader, size int64) (*http.Response, error) {
	c.mu.Lock()
	base, tok, knownCA := c.cfg.HubURL, c.cfg.Token, c.cfg.CAFingerprint
	c.mu.Unlock()
	r, err := hubRequest(ctx, method, base, tok, knownCA, p, q, body, size)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(r)
	if err != nil {
		c.setOnline(false, "NAS non raggiungibile")
		return nil, err
	}
	// Il NAS comunica l'impronta della sua CA. La risposta arriva da una connessione già
	// verificata (certificato abbinato, o CA già nota), quindi ci si può fidare: da ora si
	// accetta anche un certificato firmato da quella CA.
	if ca := resp.Header.Get("X-Encluca-CA"); ca != knownCA && validFingerprint(ca) {
		c.mu.Lock()
		if c.cfg.HubURL == base { // non durante un cambio di NAS
			c.cfg.CAFingerprint = ca
			c.setPins(c.cfg.Fingerprint, ca)
			saveJSON(c.cfgPath(), &c.cfg)
		}
		c.mu.Unlock()
	}
	// versione del NAS, per l'avviso "NAS da aggiornare" (solo numeri ben formati). Le risposte
	// senza intestazione (ping, hub < 0.2.12) lasciano il valore noto: l'avviso non va e viene.
	// il proprio ID sul NAS: una revisione scritta da questo computer non è mai un conflitto
	if dv := resp.Header.Get("X-Encluca-Device"); dv != "" {
		c.mu.Lock()
		if c.cfg.HubURL == base {
			c.myDev = dv
		}
		c.mu.Unlock()
	}
	if hv, ok := resp.Header["X-Encluca-Hub-Version"]; ok {
		v := ""
		if len(hv) == 1 && validVersion(hv[0]) {
			v = hv[0]
		}
		c.mu.Lock()
		if c.cfg.HubURL == base {
			c.hubVersion = v
		}
		c.mu.Unlock()
	}
	if resp.StatusCode == http.StatusUpgradeRequired {
		// il NAS è più nuovo di questo client: niente sincronizzazione finché non si aggiorna
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		var m struct {
			Error string `json:"error"`
		}
		json.Unmarshal(b, &m)
		if m.Error == "" {
			m.Error = T("il NAS richiede una versione più recente di encluca: aggiorna questo computer")
		}
		c.setIncompatible(m.Error)
		return nil, &httpStatusErr{resp.StatusCode, b}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		c.mu.Lock()
		c.revoked = true
		c.lastErr = T("questo dispositivo è stato revocato dal NAS: abbinalo di nuovo")
		c.mu.Unlock()
		return nil, errors.New(T("dispositivo revocato"))
	}
	hp, _ := strconv.Atoi(resp.Header.Get("X-Encluca-Proto"))
	c.mu.Lock()
	c.hubProtoOK = hp >= protoVersion
	c.mu.Unlock()
	if hp < protoVersion {
		// hub più vecchio della 0.2.2: non conosce le cartelle vuote e le salverebbe come file
		resp.Body.Close()
		c.setIncompatible(T("il NAS usa una versione di encluca troppo vecchia: aggiorna l'hub alla 0.2.2 o successiva"))
		return nil, errors.New(T("NAS da aggiornare"))
	}
	c.setOnline(true, "")
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		return nil, &httpStatusErr{resp.StatusCode, b}
	}
	return resp, nil
}

func (c *Client) setOnline(on bool, msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if on != c.online {
		if on {
			c.log.Print(T("NAS raggiungibile"))
		} else {
			c.log.Print(T("NAS non raggiungibile: le modifiche restano in coda"))
		}
	}
	c.online = on
	if on {
		c.incompat = ""
		c.offlineSince = time.Time{}
	} else if c.offlineSince.IsZero() {
		c.offlineSince = time.Now()
	}
	if on {
		c.lastErr = ""
	} else if msg != "" {
		c.lastErr = msg
	}
}

// setIncompatible: il NAS risponde ma le versioni non sono compatibili. Non si sincronizza,
// ma non è "il NAS non risponde": avviso dedicato con il motivo.
func (c *Client) setIncompatible(msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.online = false
	c.offlineSince = time.Time{}
	c.incompat = msg
	c.lastErr = msg
}

func (c *Client) getJSON(ctx context.Context, p string, q url.Values, out any) error {
	resp, err := c.req(ctx, http.MethodGet, p, q, nil, -1)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) fetchMeta(ctx context.Context) (*vaultMeta, error) {
	var m vaultMeta
	err := c.getJSON(ctx, "/api/v1/meta", nil, &m)
	if err == nil {
		b, _ := json.Marshal(&m)
		writeFileAtomic(c.metaCache(), b, 0o600)
		return &m, nil
	}
	var se *httpStatusErr
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return nil, nil
	}
	// offline: usa la copia locale
	if lerr := loadJSON(c.metaCache(), &m); lerr == nil {
		return &m, nil
	}
	return nil, err
}

// ---------- cifratura nomi ----------

func (c *Client) encPathLocked(rel string) (string, error) {
	if e, ok := c.encCache[rel]; ok {
		return e, nil
	}
	e, err := c.cip.EncryptPath(rel)
	if err != nil {
		return "", err
	}
	if len(c.encCache) > 200000 {
		c.encCache = map[string]string{}
	}
	c.encCache[rel] = e
	return e, nil
}

func ignored(name string) bool {
	if name == readmeName || strings.HasPrefix(name, tmpPrefix) {
		return true
	}
	switch name {
	case ".DS_Store", "Thumbs.db", "desktop.ini", ".directory":
		return true
	}
	return strings.HasPrefix(name, "~$") || strings.HasPrefix(name, ".~lock.") ||
		strings.HasSuffix(name, ".crdownload") || strings.HasSuffix(name, ".part") ||
		strings.HasPrefix(name, "._")
}

// ---------- scansione della cartella aperta ----------

// encryptToMirror cifra un file in chiaro nella copia locale cifrata.
// Restituisce sha e dimensione del cifrato e l'hash del chiaro.
func (c *Client) encryptToMirror(src, enc string) (csha string, csize int64, phash string, err error) {
	f, err := os.Open(src)
	if err != nil {
		return
	}
	defer f.Close()
	tmp, err := os.CreateTemp(c.tmpDir(), "enc-*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	ph := sha256.New()
	ch := sha256.New()
	cw := &countWriter{w: io.MultiWriter(tmp, ch)}
	err = c.cip.EncryptStream(cw, io.TeeReader(f, ph))
	if err == nil {
		err = tmp.Sync()
	}
	tmp.Close()
	if err != nil {
		return
	}
	dst := c.mirrorPath(enc)
	if err = os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return
	}
	if err = os.Rename(tmp.Name(), dst); err != nil {
		return
	}
	return hex.EncodeToString(ch.Sum(nil)), cw.n, hex.EncodeToString(ph.Sum(nil)), nil
}

type countWriter struct {
	w io.Writer
	n int64
}

func (cw *countWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n += int64(n)
	return n, err
}

// scanFileLocked controlla un file della cartella aperta; se è cambiato lo cifra e lo mette in coda.
func (c *Client) scanFileLocked(enc, rel string, info fs.FileInfo) (bool, error) {
	st := c.st.Files[enc]
	if st != nil && st.Dir {
		// al posto della cartella vuota ora c'è un file con lo stesso nome
		st.Dir, st.Plain = false, nil
	}
	mt, sz := info.ModTime().UnixNano(), info.Size()
	if st != nil && !st.Del && st.Plain != nil && st.Plain.Size == sz && st.Plain.MTime == mt {
		return false, nil
	}
	full := filepath.Join(c.cfg.WorkDir, filepath.FromSlash(rel))
	if st != nil && !st.Del && st.Plain != nil && st.Plain.Size == sz {
		if h, _, err := hashFile(full); err == nil && h == st.Plain.Hash {
			st.Plain.MTime = mt
			return false, nil
		}
	}
	csha, csize, phash, err := c.encryptToMirror(full, enc)
	if err != nil {
		return false, err
	}
	// se il file è cambiato mentre lo leggevamo, riproviamo al giro successivo
	if info2, err := os.Stat(full); err != nil || info2.Size() != sz || info2.ModTime().UnixNano() != mt {
		if st != nil && st.Plain != nil {
			st.Plain.MTime = -1
		}
		return false, nil
	}
	if st == nil {
		st = &fstate{}
		c.st.Files[enc] = st
	}
	st.Del = false
	st.SHA, st.Size, st.MTime = csha, csize, mt
	st.Pending = "put"
	st.Plain = &plainSnap{Size: sz, MTime: mt, Hash: phash}
	c.log.Printf(T("Modificato: %s"), rel)
	return true, nil
}

// scanLocked percorre tutta la cartella aperta. strict=true restituisce errore se un file non è leggibile.
func (c *Client) scanLocked(strict bool) (changed bool, err error) {
	if c.cip == nil {
		return false, nil
	}
	work := c.cfg.WorkDir
	if _, err := os.Stat(work); err != nil {
		c.lastErr = T("la cartella aperta non esiste più: ") + work
		return false, errors.New(c.lastErr)
	}
	seen := map[string]bool{}
	var dirs []string             // cartelle incontrate (percorsi assoluti)
	hasChild := map[string]bool{} // cartelle con almeno un elemento non ignorato
	hasLocal := map[string]bool{} // cartelle con dentro una modifica fatta su questo PC
	markLocal := func(p string) {
		for d := filepath.Dir(p); d != work && strings.HasPrefix(d, work); d = filepath.Dir(d) {
			hasLocal[d] = true
		}
	}
	// la scansione percorre tutta la cartella: l'elenco dei problemi si ricostruisce da zero,
	// così sparisce la segnalazione di un file rinominato o spostato
	c.problems = map[string]string{}
	c.renames = map[string]string{}
	var firstErr error
	walkErr := filepath.WalkDir(work, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if p == work {
			return nil
		}
		if ignored(d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		hasChild[filepath.Dir(p)] = true
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(work, p)
		rel = filepath.ToSlash(rel)
		enc, err := c.encPathLocked(rel)
		if err != nil {
			c.problems[rel] = T("nome troppo lungo per essere cifrato: accorcialo")
			if errors.Is(err, rcrypt.ErrNameLength) {
				c.noteLongNameLocked(rel)
			}
			return nil
		}
		delete(c.problems, rel)
		seen[enc] = true
		c.noteLocalNameLocked(enc, rel)
		info, err := d.Info()
		if err != nil {
			return nil
		}
		ch, err := c.scanFileLocked(enc, rel, info)
		if err != nil {
			c.problems[rel] = T("non leggibile: ") + err.Error()
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", rel, err)
			}
			seen[enc] = true
			return nil
		}
		changed = changed || ch
		if st := c.st.Files[enc]; st != nil && st.Pending == "put" {
			markLocal(p)
		}
		return nil
	})
	if walkErr != nil && firstErr == nil {
		firstErr = walkErr
	}
	if firstErr != nil {
		// scansione incompleta (cartella illeggibile, ecc.): i file non visti NON vanno
		// considerati cancellati, altrimenti la cancellazione arriverebbe a NAS e altri PC
		if strict {
			return changed, firstErr
		}
		return changed, nil
	}
	// cartelle vuote: hanno una voce propria (quelle con contenuto esistono già grazie ai file)
	for _, p := range dirs {
		if hasChild[p] {
			continue
		}
		rel, _ := filepath.Rel(work, p)
		rel = filepath.ToSlash(rel)
		enc, err := c.encPathLocked(rel)
		if err != nil {
			c.problems[rel] = T("nome troppo lungo per essere cifrato: accorcialo")
			if errors.Is(err, rcrypt.ErrNameLength) {
				c.noteLongNameLocked(rel)
			}
			continue
		}
		seen[enc] = true
		c.noteLocalNameLocked(enc, rel)
		st := c.st.Files[enc]
		if st != nil && st.Dir && !st.Del {
			if st.Plain == nil {
				st.Plain = &plainSnap{}
			}
			continue
		}
		ns := &fstate{Dir: true, Pending: "put", Plain: &plainSnap{}}
		if st != nil {
			ns.Rev = st.Rev // ricrea sopra una voce cancellata (o sostituisce un file con lo stesso nome)
			os.Remove(c.mirrorPath(enc))
		}
		c.st.Files[enc] = ns
		markLocal(p)
		c.log.Printf(T("Nuova cartella: %s"), rel)
		changed = true
	}
	// una voce cartella con contenuto si cancella solo se il contenuto è stato aggiunto qui:
	// se è contenuto già sincronizzato, sta per arrivare dal NAS la sua cancellazione
	// (A ha svuotato la cartella e la tiene), quindi la voce resta
	for _, p := range dirs {
		if !hasChild[p] || hasLocal[p] {
			continue
		}
		rel, _ := filepath.Rel(work, p)
		if enc, err := c.encPathLocked(filepath.ToSlash(rel)); err == nil {
			if st := c.st.Files[enc]; st != nil && st.Dir && !st.Del && st.Pending == "" {
				seen[enc] = true
			}
		}
	}

	// file spariti dalla cartella = cancellati dall'utente
	var gone []string
	live := 0
	for enc, st := range c.st.Files {
		if st.Del || st.Plain == nil {
			continue
		}
		live++
		if !seen[enc] {
			gone = append(gone, enc)
		}
	}
	if len(gone) > 20 && len(gone)*2 > live && !c.allowDel {
		// protezione: molte cancellazioni insieme possono essere un errore (o un ransomware)
		if c.massDel != len(gone) {
			c.log.Printf(T("ATTENZIONE: %d file spariti insieme dalla cartella aperta. Eliminazione sospesa: confermala dall'interfaccia."), len(gone))
		}
		c.massDel = len(gone)
	} else {
		c.massDel = 0
		c.allowDel = false
		for _, enc := range gone {
			st := c.st.Files[enc]
			os.Remove(c.mirrorPath(enc))
			st.Plain = nil
			if st.Rev == 0 {
				delete(c.st.Files, enc)
			} else {
				st.Del, st.SHA, st.Size = true, "", 0
				st.Pending = "del"
			}
			if rel, err := c.plainRelLocked(enc); err == nil {
				if st.Dir {
					c.log.Printf(T("Cartella non più vuota o eliminata: %s"), rel)
				} else {
					c.log.Printf(T("Eliminato: %s"), rel)
				}
			}
			changed = true
		}
	}
	c.retryClashesLocked()
	if strict && firstErr != nil {
		return changed, firstErr
	}
	return changed, nil
}

// ---------- materializzazione (decifratura nella cartella aperta) ----------

func (c *Client) decryptToWorkLocked(enc string, st *fstate) error {
	rel, err := c.plainRelLocked(enc)
	if err != nil {
		return fmt.Errorf(T("nome non decifrabile: %w"), err)
	}
	if c.caseClashLocked(enc, rel) {
		return errCaseClash
	}
	src, err := os.Open(c.mirrorPath(enc))
	if err != nil {
		return err
	}
	defer src.Close()
	dst := filepath.Join(c.cfg.WorkDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), tmpPrefix+"*")
	if err != nil {
		return err
	}
	ph := sha256.New()
	err = c.cip.DecryptStream(io.MultiWriter(tmp, ph), src)
	tmp.Close()
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if st.MTime > 0 {
		t := time.Unix(0, st.MTime)
		os.Chtimes(tmp.Name(), t, t)
	}
	if fi, err := os.Stat(dst); err == nil && fi.IsDir() {
		removeIfOnlyJunk(dst) // una cartella vuota con lo stesso nome lascia il posto al file
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	info, err := os.Stat(dst)
	if err != nil {
		return err
	}
	st.Plain = &plainSnap{Size: info.Size(), MTime: info.ModTime().UnixNano(), Hash: hex.EncodeToString(ph.Sum(nil))}
	c.encCache[rel] = enc
	return nil
}

// ---------- applicazione delle modifiche remote ----------

// applyDirLocked applica una voce cartella (cartella vuota) ricevuta dal NAS.
func (c *Client) applyDirLocked(e *Entry, st *fstate) {
	if st != nil && st.Pending == "put" {
		if st.Dir && !e.Del {
			st.Rev, st.Pending, st.Conflict = e.Rev, "", 0 // creata anche qui: nessun conflitto
		} else {
			st.Rev = e.Rev // la modifica locale prevale e viene inviata sopra questa revisione
		}
		c.saveState()
		return
	}
	open := c.st.Open && c.cip != nil
	var full, rel string
	if open {
		if r, err := c.plainRelLocked(e.Path); err == nil {
			rel, full = r, filepath.Join(c.cfg.WorkDir, filepath.FromSlash(r))
		}
	}
	if e.Del {
		if st != nil && !st.Del {
			c.recentDels = append(c.recentDels, time.Now())
		}
		c.st.Files[e.Path] = &fstate{Rev: e.Rev, Dir: true, Del: true}
		if full != "" {
			if removeIfOnlyJunk(full) {
				c.log.Printf(T("Cartella eliminata da un altro dispositivo: %s"), rel)
			}
			c.removeEmptyDirsUpLocked(filepath.Dir(full))
		}
		return
	}
	ns := &fstate{Rev: e.Rev, MTime: e.MTime, Dir: true}
	c.st.Files[e.Path] = ns
	os.Remove(c.mirrorPath(e.Path)) // se prima era un file
	if full != "" {
		if fi, err := os.Lstat(full); err == nil && !fi.IsDir() {
			os.Remove(full) // il file con questo nome è stato sostituito altrove da una cartella
		}
		if !c.caseClashLocked(e.Path, rel) && os.MkdirAll(full, 0o700) == nil {
			ns.Plain = &plainSnap{}
			c.log.Printf(T("Nuova cartella da un altro dispositivo: %s"), rel)
		}
	}
}

// removeEmptyDirsUpLocked risale da dir fino alla cartella aperta (esclusa) togliendo le
// cartelle rimaste vuote o con solo file ignorati (.DS_Store, Thumbs.db, …). Si ferma a una
// cartella che è una voce cartella viva o che contiene altro.
func (c *Client) removeEmptyDirsUpLocked(dir string) {
	work := filepath.Clean(c.cfg.WorkDir)
	for d := filepath.Clean(dir); d != work && strings.HasPrefix(d, work+string(os.PathSeparator)); d = filepath.Dir(d) {
		rel, _ := filepath.Rel(work, d)
		if enc, err := c.encPathLocked(filepath.ToSlash(rel)); err == nil {
			if st := c.st.Files[enc]; st != nil && st.Dir && !st.Del {
				return
			}
		}
		if !removeIfOnlyJunk(d) {
			return
		}
	}
}

// osJunk riconosce i file di servizio creati dal sistema operativo, che si possono cancellare
// senza perdere nulla. È più stretto di ignored: download in corso e file di blocco dei
// programmi non si sincronizzano ma non vanno mai cancellati.
func osJunk(name string) bool {
	switch name {
	case ".DS_Store", "Thumbs.db", "desktop.ini", ".directory":
		return true
	}
	return strings.HasPrefix(name, "._")
}

// removeIfOnlyJunk rimuove la cartella d se è vuota o contiene solo file di servizio del sistema.
func removeIfOnlyJunk(d string) bool {
	ents, err := os.ReadDir(d)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if e.IsDir() || !osJunk(e.Name()) {
			return false
		}
	}
	for _, e := range ents {
		os.Remove(filepath.Join(d, e.Name()))
	}
	return os.Remove(d) == nil
}

func conflictName(rel, device string) string {
	dir, base := path.Split(rel)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		stem, ext = base, ""
	}
	device = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, device)
	return fmt.Sprintf("%s%s (conflitto %s %s)%s", dir, stem, device, time.Now().Format("2006-01-02 15.04.05"), ext)
}

// resolveConflictLocked sposta la versione locale in un file "(conflitto …)" che verrà caricato a parte.
func (c *Client) resolveConflictLocked(enc string) error {
	st := c.st.Files[enc]
	rel, err := c.plainRelLocked(enc)
	if err != nil {
		return err
	}
	var newRel, newEnc string
	for i := 1; ; i++ {
		base := rel
		if i > 1 {
			base = fmt.Sprintf("%s (%d)", rel, i) // conflictName lascia l'estensione in fondo
			if ext := path.Ext(rel); ext != "" {
				base = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(rel, ext), i, ext)
			}
		}
		newRel = conflictName(base, c.cfg.DeviceName)
		newEnc, err = c.encPathLocked(newRel)
		if err != nil {
			newRel = conflictName(path.Join(path.Dir(rel), fmt.Sprintf("file %d", i)), c.cfg.DeviceName)
			if newEnc, err = c.encPathLocked(newRel); err != nil {
				return err
			}
		}
		if _, used := c.st.Files[newEnc]; !used {
			break
		}
	}
	// il contenuto cifrato non dipende dal nome: basta spostare il file
	dst := c.mirrorPath(newEnc)
	os.MkdirAll(filepath.Dir(dst), 0o700)
	if err := os.Rename(c.mirrorPath(enc), dst); err != nil {
		return err
	}
	if c.st.Open {
		os.MkdirAll(filepath.Dir(filepath.Join(c.cfg.WorkDir, filepath.FromSlash(newRel))), 0o700)
		os.Rename(filepath.Join(c.cfg.WorkDir, filepath.FromSlash(rel)), filepath.Join(c.cfg.WorkDir, filepath.FromSlash(newRel)))
	}
	c.st.Files[newEnc] = &fstate{SHA: st.SHA, Size: st.Size, MTime: st.MTime, Pending: "put", Plain: st.Plain}
	st.Pending, st.Conflict, st.Plain = "", 0, nil
	st.SHA, st.Size = "", 0
	c.st.Conflicts = append(c.st.Conflicts, conflictRec{Copy: newEnc, Orig: enc, At: time.Now().UnixNano()})
	c.saveState()
	c.log.Printf(T("CONFLITTO: %s modificato anche altrove. La tua versione è salvata come %q"), rel, path.Base(newRel))
	return nil
}

// syncEntry allinea un file allo stato remoto e.
func (c *Client) syncEntry(ctx context.Context, e *Entry) error {
	if !validEncPath(e.Path) {
		// il percorso arriva dal NAS: uno non cifrato (es. "../x") porterebbe fuori dalla
		// cartella mirror. La voce si salta, senza errore, così la sincronizzazione va avanti.
		c.log.Printf(T("Il NAS ha inviato un percorso non valido, ignorato: %q"), e.Path)
		return nil
	}
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	c.mu.Lock()
	if c.cip != nil && c.st.Open {
		// prima di decidere, cattura eventuali modifiche locali non ancora viste
		if rel, err := c.plainRelLocked(e.Path); err == nil {
			if info, err := os.Stat(filepath.Join(c.cfg.WorkDir, filepath.FromSlash(rel))); err == nil && info.Mode().IsRegular() {
				c.scanFileLocked(e.Path, rel, info)
			}
		}
	}
	st := c.st.Files[e.Path]
	if st != nil && st.Rev >= e.Rev {
		c.mu.Unlock()
		return nil
	}
	if e.Dir {
		c.applyDirLocked(e, st)
		c.mu.Unlock()
		return nil
	}
	if st != nil && st.Pending == "put" && !e.Del && e.SHA == st.SHA {
		// è il nostro stesso invio, visto dal pull prima che il push ne elaborasse la risposta
		st.Rev, st.Pending, st.Conflict = e.Rev, "", 0
		c.saveState()
		c.mu.Unlock()
		return nil
	}
	if st != nil && st.Pending == "put" && !e.Del && c.ownEntryLocked(e) {
		// revisione scritta da questo computer (risposta del NAS persa, per esempio per il
		// Wi-Fi che cade): la versione locale, più recente, va semplicemente sopra
		st.Rev, st.Conflict = e.Rev, 0
		c.saveState()
		c.mu.Unlock()
		c.kick()
		return nil
	}
	if st != nil && st.Pending == "put" {
		if e.Del {
			st.Rev = e.Rev // la nostra modifica "vince" e ricrea il file
			c.mu.Unlock()
			return nil
		}
		if c.cip == nil {
			st.Conflict = e.Rev // da risolvere quando la cassaforte viene aperta
			c.mu.Unlock()
			return nil
		}
		if err := c.resolveConflictLocked(e.Path); err != nil {
			c.mu.Unlock()
			return err
		}
		st = c.st.Files[e.Path]
	}
	if e.Del && st != nil && (st.Del || st.Pending == "del") {
		// già cancellato anche qui: di solito è la nostra stessa cancellazione che torna dal NAS
		st.Rev, st.Pending, st.Del, st.Conflict = e.Rev, "", true, 0
		c.saveState()
		c.mu.Unlock()
		return nil
	}
	if st != nil && st.Pending == "del" {
		st.Pending = "" // la modifica altrui prevale sulla nostra cancellazione
	}
	if e.Del {
		if st != nil && !st.Del {
			c.recentDels = append(c.recentDels, time.Now())
		}
		os.Remove(c.mirrorPath(e.Path))
		c.st.Files[e.Path] = &fstate{Rev: e.Rev, Del: true}
		if c.st.Open && c.cip != nil {
			if rel, err := c.plainRelLocked(e.Path); err == nil {
				full := filepath.Join(c.cfg.WorkDir, filepath.FromSlash(rel))
				os.Remove(full)
				// le cartelle rimaste vuote vanno tolte, altrimenti la scansione le
				// rimanderebbe al NAS come cartelle vuote nuove
				c.removeEmptyDirsUpLocked(filepath.Dir(full))
				c.log.Printf(T("Eliminato da un altro dispositivo: %s"), rel)
			}
		}
		c.st.Files[e.Path] = &fstate{Rev: e.Rev, Del: true}
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	// scarica fuori dal lock
	resp, err := c.req(ctx, http.MethodGet, "/api/v1/file", url.Values{"p": {e.Path}}, nil, -1)
	if err != nil {
		var se *httpStatusErr
		if errors.As(err, &se) && se.Code == http.StatusNotFound {
			return nil // nel frattempo cancellato: arriverà come modifica successiva
		}
		return err
	}
	defer resp.Body.Close()
	tmp, err := os.CreateTemp(c.tmpDir(), "dl-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	hs := sha256.New()
	c.live.recvFly.Store(0)
	n, err := io.Copy(io.MultiWriter(tmp, hs), flyReader{resp.Body, &c.live.recvFly})
	if err == nil {
		err = tmp.Sync()
	}
	tmp.Close()
	if err != nil {
		return err
	}
	rev, _ := strconv.ParseInt(resp.Header.Get("X-Rev"), 10, 64)
	sum := hex.EncodeToString(hs.Sum(nil))
	if sum != resp.Header.Get("X-Sha") {
		return errors.New(T("download corrotto, riprovo"))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	st = c.st.Files[e.Path]
	if st != nil && st.Pending == "put" {
		st.Conflict = rev // modificato localmente mentre scaricavamo
		return nil
	}
	dst := c.mirrorPath(e.Path)
	os.MkdirAll(filepath.Dir(dst), 0o700)
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return err
	}
	nst := &fstate{Rev: rev, SHA: sum, Size: n, MTime: e.MTime}
	c.st.Files[e.Path] = nst
	if c.st.Open && c.cip != nil {
		if err := c.decryptToWorkLocked(e.Path, nst); errors.Is(err, errCaseClash) {
			// già segnalato: la voce resta cifrata e compare quando l'altra viene rinominata
		} else if err != nil {
			c.log.Printf(T("ERRORE decifratura %s: %v"), e.Path, err)
		} else if rel, err := c.plainRelLocked(e.Path); err == nil {
			c.log.Printf(T("Aggiornato da un altro dispositivo: %s"), rel)
		}
	}
	return nil
}

func (c *Client) pullLoop(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		if !c.paired() {
			select {
			case <-ctx.Done():
				return
			case <-c.pullReset:
			case <-time.After(2 * time.Second):
			}
			continue
		}
		c.mu.Lock()
		since, gen := c.st.Seq, c.hubGen
		c.mu.Unlock()
		var res struct {
			Seq     int64    `json:"seq"`
			Entries []*Entry `json:"entries"`
		}
		rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		c.mu.Lock()
		c.pullAbort = cancel
		c.mu.Unlock()
		err := c.getJSON(rctx, "/api/v1/changes", url.Values{"since": {strconv.FormatInt(since, 10)}, "wait": {"25"}}, &res)
		cancel()
		if err == nil && !c.sameHub(gen) {
			continue // risposta del NAS precedente: lo stato è già del NAS nuovo
		}
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-c.pullReset:
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		if hasDeletes(res.Entries) {
			// le eliminazioni di un altro PC arrivano una alla volta: si aspetta un attimo e si
			// rilegge, così una cancellazione di massa si vede tutta insieme
			select {
			case <-ctx.Done():
				return
			case <-time.After(recvDelSettle):
			}
			rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			err := c.getJSON(rctx, "/api/v1/changes", url.Values{"since": {strconv.FormatInt(since, 10)}}, &res)
			cancel()
			if err != nil {
				continue
			}
		}
		if c.holdMassRecvDelete(res.Entries) {
			select {
			case <-ctx.Done():
				return
			case <-c.pullReset:
			case <-time.After(5 * time.Second):
			}
			continue
		}
		ok := true
		if len(res.Entries) > 0 {
			rp := &progress{Total: len(res.Entries)}
			for _, e := range res.Entries {
				rp.TotalBytes += e.Size
			}
			c.mu.Lock()
			c.recvProg = rp
			c.mu.Unlock()
		}
		for _, e := range res.Entries {
			if !c.sameHub(gen) {
				ok = false
				break
			}
			if err := c.syncEntry(ctx, e); err != nil {
				c.log.Printf(T("Sincronizzazione interrotta: %v"), err)
				ok = false
				break
			}
			c.mu.Lock()
			if c.hubGen == gen {
				c.st.Seq = e.Seq
			}
			if c.recvProg != nil {
				c.recvProg.Done++
				c.recvProg.DoneBytes += e.Size
			}
			c.live.recvFly.Store(0) // ora conteggiato in DoneBytes
			c.mu.Unlock()
		}
		c.mu.Lock()
		c.recvProg = nil
		c.live.recvFly.Store(0)
		c.mu.Unlock()
		c.mu.Lock()
		if ok && c.hubGen == gen {
			c.st.Seq = max(c.st.Seq, res.Seq)
			c.lastSync = time.Now()
		}
		if len(res.Entries) > 0 {
			c.saveState()
		}
		c.mu.Unlock()
		if len(res.Entries) > 0 {
			c.kick()
		}
		if !ok {
			time.Sleep(backoff)
		}
	}
}

// holdMassRecvDelete decide se sospendere un gruppo di modifiche che cancellerebbe insieme
// molti file presenti qui (più di 20 e più della metà). Le modifiche restano sul NAS: si
// applicano dopo la conferma, oppure spariscono da sole se i file vengono ripristinati dal
// cestino del NAS.
const (
	recvDelSettle = 2 * time.Second
	recvDelWindow = 10 * time.Minute
)

func hasDeletes(entries []*Entry) bool {
	for _, e := range entries {
		if e.Del {
			return true
		}
	}
	return false
}

func (c *Client) holdMassRecvDelete(entries []*Entry) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	// conta anche le eliminazioni applicate negli ultimi minuti: una cancellazione di massa
	// non deve passare solo perché arriva a pezzi
	recent := c.recentDels[:0]
	for _, ts := range c.recentDels {
		if time.Since(ts) < recvDelWindow {
			recent = append(recent, ts)
		}
	}
	c.recentDels = recent
	live, dels := len(recent), len(recent)
	for _, st := range c.st.Files {
		if !st.Del {
			live++
		}
	}
	for _, e := range entries {
		if st := c.st.Files[e.Path]; e.Del && st != nil && !st.Del && st.Rev < e.Rev {
			dels++
		}
	}
	if dels <= 20 || dels*2 <= live || c.allowRecvDel {
		if c.massRecvDel > 0 && !c.allowRecvDel {
			c.log.Print(T("Le eliminazioni in arrivo dal NAS non sono più in sospeso"))
		}
		if c.allowRecvDel {
			c.recentDels = nil // confermate: non contano più per la prossima volta
		}
		c.massRecvDel = 0
		c.allowRecvDel = false
		return false
	}
	if c.massRecvDel != dels {
		c.log.Printf(T("ATTENZIONE: il NAS chiede di eliminare %d file insieme. Eliminazione sospesa: confermala dall'interfaccia, oppure ripristina i file dal cestino del NAS."), dels)
	}
	c.massRecvDel = dels
	return true
}

// ConfirmRecvDeletes applica le eliminazioni di massa in arrivo dal NAS.
func (c *Client) ConfirmRecvDeletes() {
	c.mu.Lock()
	c.allowRecvDel = c.massRecvDel > 0
	c.mu.Unlock()
	select {
	case c.pullReset <- struct{}{}:
	default:
	}
}

// ---------- invio delle modifiche locali ----------

func (c *Client) pushOnce(ctx context.Context) {
	// prima di scrivere sul NAS ci si assicura che sia aggiornato: la verifica sulla risposta
	// arriverebbe tardi, a scrittura già fatta
	c.mu.Lock()
	protoOK := c.hubProtoOK
	c.mu.Unlock()
	if !protoOK {
		resp, err := c.req(ctx, http.MethodGet, "/api/v1/ping", nil, nil, -1)
		if err != nil {
			return
		}
		resp.Body.Close()
	}
	c.mu.Lock()
	type job struct {
		enc string
		st  fstate
	}
	var jobs []job
	var deferred []string
	for enc, st := range c.st.Files {
		if st.Conflict > 0 {
			deferred = append(deferred, enc)
			continue
		}
		if st.Pending != "" {
			jobs = append(jobs, job{enc, *st})
		}
	}
	canResolve := c.cip != nil
	c.mu.Unlock()
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].enc < jobs[j].enc })

	// conflitti in sospeso: si risolvono solo con la cassaforte aperta (servono i nomi in chiaro)
	if canResolve {
		for _, enc := range deferred {
			var e Entry
			if err := c.getJSON(ctx, "/api/v1/entry", url.Values{"p": {enc}}, &e); err != nil {
				var se *httpStatusErr
				if errors.As(err, &se) && se.Code == http.StatusNotFound {
					c.mu.Lock()
					if st := c.st.Files[enc]; st != nil {
						st.Conflict, st.Rev = 0, 0
					}
					c.mu.Unlock()
					continue
				}
				return
			}
			if e.Path != enc {
				c.log.Printf(T("Il NAS ha inviato un percorso non valido, ignorato: %q"), e.Path)
				continue
			}
			c.mu.Lock()
			st := c.st.Files[enc]
			if st == nil || st.Conflict == 0 {
				c.mu.Unlock() // già risolto nel frattempo (es. dal pull)
				continue
			}
			st.Conflict = 0
			if st.Rev >= e.Rev {
				st.Rev = e.Rev - 1 // forza la rivalutazione
			}
			c.mu.Unlock()
			if err := c.syncEntry(ctx, &e); err != nil {
				c.mu.Lock()
				if st := c.st.Files[enc]; st != nil && st.Pending == "put" {
					st.Conflict = e.Rev
				}
				c.mu.Unlock()
				return
			}
		}
	}

	// avanzamento: prima di elaborare il job i sono completati i job precedenti
	if len(jobs) > 0 {
		var total int64
		for _, j := range jobs {
			total += max(j.st.Size, 0)
		}
		c.mu.Lock()
		c.sendProg = &progress{Total: len(jobs), TotalBytes: total}
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			c.sendProg = nil
			c.live.sendFly.Store(0)
			c.mu.Unlock()
		}()
	}
	var sentBytes int64
	for i, j := range jobs {
		c.mu.Lock()
		if c.sendProg != nil {
			c.sendProg.Done, c.sendProg.DoneBytes = i, sentBytes
		}
		c.live.sendFly.Store(0) // il file precedente è in DoneBytes
		c.mu.Unlock()
		sentBytes += max(j.st.Size, 0)
		if ctx.Err() != nil {
			return
		}
		var resp *http.Response
		var err error
		switch j.st.Pending {
		case "put":
			if j.st.Dir {
				q := url.Values{"p": {j.enc}, "base": {strconv.FormatInt(j.st.Rev, 10)}, "dir": {"1"}, "mtime": {strconv.FormatInt(j.st.MTime, 10)}}
				resp, err = c.req(ctx, http.MethodPut, "/api/v1/file", q, nil, -1)
				break
			}
			f, ferr := os.Open(c.mirrorPath(j.enc))
			if ferr != nil {
				continue // sostituito nel frattempo: riprova al prossimo giro
			}
			q := url.Values{"p": {j.enc}, "base": {strconv.FormatInt(j.st.Rev, 10)}, "sha": {j.st.SHA}, "mtime": {strconv.FormatInt(j.st.MTime, 10)}}
			resp, err = c.req(ctx, http.MethodPut, "/api/v1/file", q, flyReader{f, &c.live.sendFly}, j.st.Size)
			f.Close()
		case "del":
			resp, err = c.req(ctx, http.MethodDelete, "/api/v1/file", url.Values{"p": {j.enc}, "base": {strconv.FormatInt(j.st.Rev, 10)}}, nil, -1)
		}
		var se *httpStatusErr
		if errors.As(err, &se) {
			var cur Entry
			json.Unmarshal(se.Body, &cur)
			c.mu.Lock()
			st := c.st.Files[j.enc]
			switch {
			case st == nil:
			case se.Code == http.StatusConflict && j.st.Pending == "put" && st.Dir:
				// cartella vuota: nessun contenuto da salvare, quindi nessuna copia di conflitto
				switch {
				case cur.Dir && !cur.Del: // creata anche altrove
					st.Rev, st.Pending = cur.Rev, ""
				case !cur.Dir && !cur.Del && cur.Rev > 0: // sul NAS è un file: vince il file
					delete(c.st.Files, j.enc)
					c.st.Seq = 0
				default:
					st.Rev = cur.Rev // ricrea sopra la voce attuale al prossimo giro
				}
			case se.Code == http.StatusConflict && j.st.Pending == "put" && !cur.Del && c.ownEntryLocked(&cur):
				// revisione scritta da noi, risposta persa: si riprova sopra di essa
				st.Rev, st.Conflict = cur.Rev, 0
				c.kick()
			case se.Code == http.StatusConflict && j.st.Pending == "put":
				st.Conflict = max(cur.Rev, st.Rev+1)
			case se.Code == http.StatusConflict && j.st.Pending == "del":
				st.Pending = "" // modificato altrove: lo riscarichiamo
				st.Rev = 0
				c.st.Seq = 0
			case se.Code == http.StatusNotFound && j.st.Pending == "del":
				delete(c.st.Files, j.enc)
			default:
				c.log.Printf(T("Errore dal NAS: %v"), err)
			}
			c.saveState()
			c.mu.Unlock()
			continue
		}
		if err != nil {
			return // offline: riprova più tardi
		}
		var e Entry
		json.NewDecoder(resp.Body).Decode(&e)
		resp.Body.Close()
		c.mu.Lock()
		if st := c.st.Files[j.enc]; st != nil {
			st.Rev = max(st.Rev, e.Rev)
			if st.Pending == j.st.Pending && st.SHA == j.st.SHA {
				st.Pending = ""
				// l'hub ha accettato la nostra revisione: un eventuale "conflitto" segnato nel
				// frattempo dal pull era il nostro stesso invio, oppure una revisione successiva
				// di un altro dispositivo, che va semplicemente riscaricata
				if st.Conflict > e.Rev {
					c.st.Seq = 0
				}
				st.Conflict = 0
			}
		}
		c.lastSync = time.Now()
		c.saveState()
		c.mu.Unlock()
	}
}

func (c *Client) pushLoop(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		case <-t.C:
		}
		if c.paired() {
			c.pushOnce(ctx)
		}
	}
}

func (c *Client) scanLoop(ctx context.Context) {
	t := time.NewTicker(scanInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c.mu.Lock()
		var changed bool
		if c.cip != nil && c.st.Open && c.busy == "" {
			changed, _ = c.scanLocked(false)
			if changed {
				c.noteActivityLocked(time.Now())
				c.saveState()
			}
		}
		c.mu.Unlock()
		if changed {
			c.kick()
		}
		c.autoCloseTick(time.Now())
	}
}

// ---------- operazioni dell'utente ----------

// pairCode è il contenuto di un codice di abbinamento. EL2 (attuale) contiene una chiave
// monouso da scambiare con il token; EL1 (hub fino alla 0.1.6) conteneva direttamente il token.
type pairCode struct {
	URL, Token, Key, Fingerprint string
	CA                           string // impronta della CA del NAS (codici generati dalla 0.2.6)
}

func parsePairCode(code string) (pairCode, error) {
	code = strings.TrimSpace(code)
	bad := errors.New(T("codice di abbinamento non valido"))
	var ver string
	switch {
	case strings.HasPrefix(code, "EL2-"):
		ver = "EL2"
	case strings.HasPrefix(code, "EL1-"):
		ver = "EL1"
	default:
		return pairCode{}, bad
	}
	raw, err := base64.RawURLEncoding.DecodeString(code[4:])
	if err != nil {
		return pairCode{}, bad
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) != nil || m["f"] == "" {
		return pairCode{}, bad
	}
	pc := pairCode{URL: m["u"], Fingerprint: m["f"]}
	if validFingerprint(m["c"]) {
		pc.CA = m["c"]
	}
	if ver == "EL2" {
		pc.Key = m["k"]
	} else {
		pc.Token = m["t"]
	}
	if pc.Key == "" && pc.Token == "" {
		return pairCode{}, bad
	}
	return pc, nil
}

// claimPair scambia la chiave monouso con il token definitivo del dispositivo.
func (c *Client) claimPair(ctx context.Context, key string) (string, error) {
	c.mu.Lock()
	base, hc := c.cfg.HubURL, c.hc
	c.mu.Unlock()
	if err := checkHubURL(base); err != nil {
		return "", err
	}
	b, _ := json.Marshal(map[string]string{"Key": key})
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/pair", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(r)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct{ Token, Error string }
	json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
	if resp.StatusCode != http.StatusOK || out.Token == "" {
		if out.Error == "" {
			out.Error = resp.Status
		}
		return "", errors.New(out.Error)
	}
	return out.Token, nil
}

// pendingLocked conta i file con modifiche non ancora accettate dal NAS.
func (c *Client) pendingLocked() int {
	n := 0
	for _, st := range c.st.Files {
		if st.Pending != "" || st.Conflict > 0 {
			n++
		}
	}
	return n
}

func (c *Client) Pair(code, hubURL, name string) error {
	pc, err := parsePairCode(code)
	if err != nil {
		return err
	}
	u := pc.URL
	if strings.TrimSpace(hubURL) != "" {
		u = strings.TrimSpace(hubURL)
	}
	if !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}
	c.mu.Lock()
	if c.st.Open {
		c.mu.Unlock()
		return errors.New(T("chiudi la cassaforte prima di cambiare NAS"))
	}
	old := c.cfg
	oldMeta, _ := os.ReadFile(c.metaCache())
	c.cfg.HubURL, c.cfg.Token, c.cfg.Fingerprint = strings.TrimRight(u, "/"), pc.Token, pc.Fingerprint
	c.cfg.CAFingerprint = pc.CA
	c.hubVersion = "" // si saprà dal nuovo NAS
	c.myDev = ""
	if strings.TrimSpace(name) != "" {
		c.cfg.DeviceName = strings.TrimSpace(name)
	}
	c.setupHTTP()
	c.mu.Unlock()
	restore := func() {
		c.mu.Lock()
		c.cfg = old
		c.setupHTTP()
		if oldMeta != nil {
			writeFileAtomic(c.metaCache(), oldMeta, 0o600)
		}
		c.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if pc.Key != "" {
		// prima si verifica che il NAS risponda (e che il certificato sia quello giusto),
		// così un errore di rete non consuma il codice monouso
		var ping map[string]any
		if err := c.getJSON(ctx, "/api/v1/ping", nil, &ping); err != nil {
			restore()
			return fmt.Errorf(T("impossibile contattare il NAS: %w"), err)
		}
		tok, err := c.claimPair(ctx, pc.Key)
		if err != nil {
			restore()
			return err
		}
		c.mu.Lock()
		c.cfg.Token = tok
		c.mu.Unlock()
	}
	meta, err := c.fetchMeta(ctx)
	if err != nil {
		restore()
		return fmt.Errorf(T("impossibile contattare il NAS: %w"), err)
	}
	c.mu.Lock()
	if old.Fingerprint != pc.Fingerprint {
		// nuovo NAS: si riparte da zero con la copia locale. La copia cifrata non si butta mai:
		// è una copia completa della cassaforte e, se il NAS precedente si è rotto, può
		// ripopolare quello nuovo (LEGGIMI, "Se il NAS si rompe"). Va in un archivio con stato,
		// configurazione e metadati (senza i metadati non si decifra). Si sposta, non si copia.
		if n := c.pendingLocked(); n > 0 || hasFiles(c.mirrorDir()) {
			arch := filepath.Join(c.dir, "nas-precedente-"+time.Now().Format("20060102-150405"))
			if err := os.MkdirAll(arch, 0o700); err == nil {
				os.Rename(c.mirrorDir(), filepath.Join(arch, "mirror"))
				saveJSON(filepath.Join(arch, "state.json"), &c.st)
				saveJSON(filepath.Join(arch, "config.json"), &old)
				if oldMeta != nil {
					writeFileAtomic(filepath.Join(arch, "vault-meta.json"), oldMeta, 0o600)
					c.cfg.PrevVault = arch
				}
				if n > 0 {
					c.log.Printf(T("ATTENZIONE: %d modifiche non erano ancora arrivate al NAS precedente: conservate (cifrate) in %s"), n, arch)
				}
				c.log.Printf(T("Copia cifrata della cassaforte del NAS precedente conservata in %s (si può cancellare quando non serve più)"), arch)
			}
		}
		os.RemoveAll(c.mirrorDir())
		os.MkdirAll(c.mirrorDir(), 0o700)
		c.hubGen++
		if c.pullAbort != nil {
			c.pullAbort() // l'attesa in corso è verso il NAS precedente
		}
		c.st = clientState{Files: map[string]*fstate{}}
		c.saveState()
		if meta == nil {
			os.Remove(c.metaCache()) // i metadati erano della cassaforte del NAS precedente
		}
	}
	c.revoked = false
	err = saveJSON(c.cfgPath(), &c.cfg)
	c.mu.Unlock()
	c.log.Printf(T("Abbinato al NAS %s come %q"), u, c.cfg.DeviceName)
	select {
	case c.pullReset <- struct{}{}:
	default:
	}
	return err
}

func (c *Client) sameHub(gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hubGen == gen
}

// hasFiles dice se nella cartella (o nelle sottocartelle) c'è almeno un file.
func hasFiles(dir string) bool {
	found := false
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// prevVaultLocked restituisce l'archivio con la copia della cassaforte del NAS precedente, se
// esiste ancora e il NAS attuale non ha (ancora) una cassaforte (c.mu già preso).
func (c *Client) prevVaultLocked() string {
	p := c.cfg.PrevVault
	if p == "" {
		return ""
	}
	if _, err := os.Stat(c.metaCache()); err == nil {
		return "" // il NAS ha una cassaforte (ripopolato, o creata con conferma)
	}
	if !hasFiles(filepath.Join(p, "mirror")) {
		return "" // archivio cancellato o svuotato (usato per ripopolare il NAS)
	}
	return p
}

// prevVaultError: "Crea la cassaforte" su un NAS senza cassaforte mentre questo computer ha la
// copia di quella del NAS precedente. Serve una conferma esplicita.
type prevVaultError struct{ path string }

func (e *prevVaultError) Error() string {
	return fmt.Sprintf(T("questo computer ha la copia completa della cassaforte del NAS precedente in %s: se questo NAS sostituisce quello vecchio, usa \"Ripristina il NAS da questo computer\" (LEGGIMI, \"Se il NAS si rompe\"). Crea una cassaforte nuova solo se è proprio quello che vuoi"), e.path)
}

func (c *Client) CreateVault(password string) error { return c.CreateVaultForce(password, false) }

// CreateVaultForce crea la cassaforte; con force=false si rifiuta se questo computer ha la
// copia della cassaforte del NAS precedente (vedi prevVaultLocked).
func (c *Client) CreateVaultForce(password string, force bool) error {
	if len([]rune(password)) < minPasswordLen {
		return fmt.Errorf(T("la password deve avere almeno %d caratteri"), minPasswordLen)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m, err := c.fetchMeta(ctx)
	if err != nil {
		return err
	}
	if m != nil {
		return errors.New(T("la cassaforte esiste già: usa Apri"))
	}
	if !force {
		c.mu.Lock()
		p := c.prevVaultLocked()
		c.mu.Unlock()
		if p != "" {
			return &prevVaultError{path: p}
		}
	}
	salt := randPassword(32)
	cip, err := rcrypt.New(password, salt)
	if err != nil {
		return err
	}
	chk, _ := cip.Seal([]byte(checkPlain))
	meta := vaultMeta{V: 1, Salt: salt, Check: base64.StdEncoding.EncodeToString(chk), Created: time.Now().Format(time.RFC3339), Format: "rclone-crypt standard, directory_name_encryption=true, password2=salt"}
	b, _ := json.Marshal(&meta)
	resp, err := c.req(ctx, http.MethodPut, "/api/v1/meta", nil, bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return err
	}
	resp.Body.Close()
	writeFileAtomic(c.metaCache(), b, 0o600)
	c.log.Print(T("Cassaforte creata"))
	return c.Open(password)
}

func (c *Client) Open(password string) error {
	c.mu.Lock()
	updating := c.updating
	c.mu.Unlock()
	if updating {
		return errors.New(T("aggiornamento in corso: riprova tra qualche secondo"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var m *vaultMeta
	var err error
	if c.paired() {
		m, err = c.fetchMeta(ctx)
	} else {
		var lm vaultMeta
		if loadJSON(c.metaCache(), &lm) == nil {
			m = &lm
		}
	}
	if err != nil {
		return err
	}
	if m == nil {
		return errors.New(T("la cassaforte non è ancora stata creata"))
	}
	cip, err := rcrypt.New(password, m.Salt)
	if err != nil {
		return err
	}
	chk, _ := base64.StdEncoding.DecodeString(m.Check)
	if plain, err := cip.Open(chk); err != nil || string(plain) != checkPlain {
		return errors.New(T("password errata"))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cip != nil {
		return nil
	}
	if c.updating { // l'installazione è iniziata mentre si verificava la password
		return errors.New(T("aggiornamento in corso: riprova tra qualche secondo"))
	}
	work := c.cfg.WorkDir
	recovering := c.st.Open
	if recovering {
		if _, err := os.Stat(work); err != nil {
			recovering = false
		}
	}
	if !recovering {
		if ents, err := os.ReadDir(work); err == nil && len(ents) > 0 {
			return fmt.Errorf(T("la cartella %s esiste già e non è vuota: spostala o svuotala"), work)
		}
		for _, st := range c.st.Files {
			st.Plain = nil
		}
	}
	// la cartella aperta conterrà i file in chiaro: deve essere una cartella vera, di questo
	// utente e non accessibile ad altri (su un PC con più utenti qualcun altro potrebbe
	// averla preparata, o aver cambiato il percorso dall'interfaccia locale)
	if fi, err := os.Lstat(work); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf(T("%s è un collegamento simbolico: scegli una cartella vera"), work)
		}
		if !fi.IsDir() || !ownedByMe(work, fi) {
			return fmt.Errorf(T("%s non è una cartella di questo utente: scegline un'altra"), work)
		}
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		return err
	}
	if err := restrictDir(work); err != nil {
		return err
	}
	c.cip = cip
	c.encCache = map[string]string{}
	c.caseFold = caseFoldProbe(work)
	c.fold, c.clash = map[string]string{}, map[string]string{}
	c.setBusyLocked("apertura")
	defer c.setBusyLocked("")
	os.WriteFile(filepath.Join(work, readmeName), []byte(readmeText), 0o600)
	markFolder(work)
	var failed int
	// ordine fisso: se due nomi coincidono a parte le maiuscole, viene mostrato sempre lo stesso
	encs := make([]string, 0, len(c.st.Files))
	for enc := range c.st.Files {
		encs = append(encs, enc)
	}
	sort.Strings(encs)
	// avanzamento per la pagina: i file che il ciclo qui sotto decifrerà
	wp := &progress{}
	for _, enc := range encs {
		st := c.st.Files[enc]
		if st.Del || st.Dir || (recovering && st.Plain != nil) {
			continue
		}
		if _, err := os.Stat(c.mirrorPath(enc)); err == nil {
			wp.Total++
			wp.TotalBytes += st.Size
		}
	}
	c.setWorkProgress(wp)
	defer c.setWorkProgress(nil)
	for _, enc := range encs {
		st := c.st.Files[enc]
		if st.Del {
			continue
		}
		if recovering && st.Plain != nil {
			if rel, err := c.plainRelLocked(enc); err == nil {
				c.noteLocalNameLocked(enc, rel)
			}
			continue
		}
		if st.Dir {
			if rel, err := c.plainRelLocked(enc); err == nil && !c.caseClashLocked(enc, rel) && os.MkdirAll(filepath.Join(work, filepath.FromSlash(rel)), 0o700) == nil {
				st.Plain = &plainSnap{}
			}
			continue
		}
		if _, err := os.Stat(c.mirrorPath(enc)); err != nil {
			continue
		}
		if err := c.decryptToWorkLocked(enc, st); err != nil && !errors.Is(err, errCaseClash) {
			failed++
			c.log.Printf(T("ERRORE decifratura di un file: %v"), err)
		}
		c.workFileDone(st.Size)
		if openFileDone != nil {
			openFileDone()
		}
	}
	c.st.Open = true
	c.noteActivityLocked(time.Now())
	c.saveState()
	if recovering {
		c.log.Printf(T("Cassaforte riaperta (ripresa dopo un'interruzione): %s"), work)
	} else {
		c.log.Printf(T("Cassaforte aperta in %s"), work)
	}
	if failed > 0 {
		c.lastErr = fmt.Sprintf("%d file non decifrabili (vedi registro)", failed)
	}
	c.kick()
	return nil
}

// Close cifra le ultime modifiche, prova a inviarle e cancella la cartella in chiaro.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.cip == nil {
		open := c.st.Open
		c.mu.Unlock()
		if open {
			return errors.New(T("la cassaforte era rimasta aperta: inserisci la password e premi Apri, poi chiudi"))
		}
		return nil
	}
	if c.busy != "" {
		c.mu.Unlock()
		return errCloseBusy
	}
	// un programma con un file aperto perderebbe le modifiche non salvate (vedi inuse.go)
	work := c.cfg.WorkDir
	c.mu.Unlock()
	if files, err := filesInUse(work); err != nil {
		c.log.Printf(T("controllo dei file aperti non riuscito: %v"), err)
	} else if len(files) > 0 {
		return &inUseError{Files: files}
	}
	c.mu.Lock()
	if c.cip == nil {
		c.mu.Unlock()
		return nil // chiusa nel frattempo
	}
	if c.busy != "" {
		c.mu.Unlock()
		return errCloseBusy
	}
	c.setBusyLocked("chiusura")
	if _, err := c.scanLocked(true); err != nil {
		c.setBusyLocked("")
		c.mu.Unlock()
		return fmt.Errorf(T("non chiudo: %v (chiudi le applicazioni che usano i file e riprova)"), err)
	}
	if c.massDel > 0 {
		c.setBusyLocked("")
		c.mu.Unlock()
		return fmt.Errorf(T("ci sono %d eliminazioni in attesa di conferma: confermale o ripristina i file prima di chiudere"), c.massDel)
	}
	// i file con problemi (nome troppo lungo, illeggibili) esistono solo in chiaro:
	// chiudere cancellerebbe l'unica copia
	if len(c.problems) > 0 {
		names := make([]string, 0, len(c.problems))
		for rel := range c.problems {
			names = append(names, rel)
		}
		sort.Strings(names)
		if len(names) > 3 {
			names = append(names[:3], fmt.Sprintf("e altri %d", len(c.problems)-3))
		}
		c.setBusyLocked("")
		c.mu.Unlock()
		return fmt.Errorf(T("non chiudo: %d file non sono nella cassaforte e andrebbero persi (%s). Rinominali o spostali fuori dalla cartella, poi chiudi"), len(c.problems), strings.Join(names, "; "))
	}
	c.saveState()
	c.mu.Unlock()

	// prova a inviare subito (non obbligatorio: se il NAS è spento resta in coda cifrato)
	if c.paired() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		c.pushOnce(ctx)
		cancel()
	}

	if closeBeforeRemove != nil {
		closeBeforeRemove()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.setBusyLocked("")
	// durante l'invio il lock era libero: un file salvato in quel momento sarebbe cancellato
	// senza essere cifrato. Un'ultima scansione: se c'è qualcosa di nuovo la cassaforte resta aperta.
	if changed, err := c.scanLocked(true); err != nil || changed || len(c.problems) > 0 {
		c.saveState()
		c.kick()
		return errors.New(T("ci sono modifiche arrivate durante la chiusura: la cassaforte resta aperta, riprova tra poco"))
	}
	err := os.RemoveAll(c.cfg.WorkDir)
	for _, st := range c.st.Files {
		st.Plain = nil
	}
	c.cip = nil
	c.encCache = map[string]string{}
	c.st.Open = false
	c.saveState()
	if err != nil {
		c.lastErr = T("alcuni file in chiaro non sono stati cancellati: ") + err.Error()
		c.log.Printf("ATTENZIONE: %s", c.lastErr)
		return errors.New(c.lastErr)
	}
	c.log.Print(T("Cassaforte chiusa: cartella in chiaro cancellata"))
	return nil
}

func (c *Client) ConfirmDeletes() {
	c.mu.Lock()
	c.allowDel = true
	c.mu.Unlock()
}

func (c *Client) OpenFolder() error {
	c.mu.Lock()
	open, work := c.cip != nil, c.cfg.WorkDir
	c.mu.Unlock()
	if !open {
		return errors.New(T("la cassaforte è chiusa"))
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", work)
	case "windows":
		cmd = exec.Command("explorer", work)
	default:
		cmd = exec.Command("xdg-open", work)
	}
	return cmd.Start()
}

// statusLocked costruisce lo stato completo (chiamare con c.mu preso).
func (c *Client) statusLocked() map[string]any {
	var files, pending, sendable, deferred int
	for _, st := range c.st.Files {
		if !st.Del && !st.Dir {
			files++
		}
		if st.Pending != "" {
			pending++
			if st.Conflict == 0 {
				sendable++ // gli altri aspettano che il conflitto venga risolto (vedi pushOnce)
			}
		}
		if st.Conflict > 0 {
			deferred++
		}
	}
	probs := []string{}
	for k, v := range c.problems {
		if c.longNameCoveredLocked(k) {
			continue // mostrato tra i nomi da rinominare, con il suggerimento
		}
		probs = append(probs, k+": "+v)
	}
	for _, rel := range c.clash {
		probs = append(probs, rel+": "+T("su questo computer esiste già un elemento con lo stesso nome a parte le maiuscole. È al sicuro nella cassaforte ma qui non è visibile: rinomina quello visibile e comparirà anche questo"))
	}
	sort.Strings(probs)
	type renameItem struct {
		Path    string `json:"path"`
		Name    string `json:"name"`
		Suggest string `json:"suggest"`
		Dir     bool   `json:"dir"`
	}
	renames := []renameItem{}
	for comp, sug := range c.renames {
		info, err := os.Lstat(filepath.Join(c.cfg.WorkDir, filepath.FromSlash(comp)))
		renames = append(renames, renameItem{comp, path.Base(comp), sug, err == nil && info.IsDir()})
	}
	sort.Slice(renames, func(i, j int) bool { return renames[i].Path < renames[j].Path })
	_, metaErr := os.Stat(c.metaCache())
	return map[string]any{
		"version": Version, "paired": c.cfg.Token != "", "revoked": c.revoked, "hubUrl": c.cfg.HubURL,
		"deviceName": c.cfg.DeviceName, "online": c.online, "lastError": c.lastErr, "lastSync": c.lastSync,
		"open": c.cip != nil, "staleOpen": c.cip == nil && c.st.Open, "workDir": c.cfg.WorkDir,
		"seq": c.st.Seq, "sendable": sendable, "files": files, "pending": pending, "deferredConflicts": deferred, "conflicts": c.conflictItemsLocked(),
		"problems": probs, "renames": renames, "lang": getLang(), "sendProgress": c.sendProg.snapshot(), "recvProgress": c.recvProg.snapshot(), "massDelete": c.massDel, "massRecvDelete": c.massRecvDel, "busy": c.busy, "vaultKnown": metaErr == nil,
		"log": c.log.Lines(), "update": c.updateStatusLocked(), "caKnown": c.cfg.CAFingerprint != "",
		"autoClose": c.autoCloseStatusLocked(time.Now()),
		"alerts":    c.alertsLocked(time.Now()), "alertCfg": c.alertCfgLocked(), "closeOnLock": c.closeOnLockLocked(), "exe": updateExePath(), "tray": !c.cfg.TrayOff,
		"hubRestore": c.hubRestoreStatusLocked(), "extCopy": c.extCopyStatusLocked(),
	}
}

// SetLang cambia la lingua dell'interfaccia e dei messaggi.
func (c *Client) SetLang(l string) error {
	if !validLang(l) {
		return errors.New("lingua non supportata / unsupported language")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg.Lang = l
	setLang(l)
	return saveJSON(c.cfgPath(), &c.cfg)
}

func (c *Client) SetWorkDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" || !filepath.IsAbs(dir) {
		return errors.New(T("indica un percorso assoluto"))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.Open {
		return errors.New(T("chiudi la cassaforte prima di cambiare cartella"))
	}
	c.cfg.WorkDir = dir
	return saveJSON(c.cfgPath(), &c.cfg)
}

func (c *Client) run(ctx context.Context) {
	for _, loop := range []func(context.Context){c.pullLoop, c.pushLoop, c.scanLoop, c.backupLoop, c.statusLoop} {
		c.loops.Add(1)
		go func() { defer c.loops.Done(); loop(ctx) }()
	}
	c.mu.Lock()
	if c.st.Open {
		c.log.Print(T("La cassaforte era rimasta aperta (riavvio?): apri con la password per riprendere e poi chiudi"))
	}
	c.mu.Unlock()
}

// SyncNow invia subito la coda e verifica il contatto con il NAS, restituendo l'esito
// (per il pulsante "Sincronizza ora"). La ricezione continua in parallelo nel pullLoop.
func (c *Client) SyncNow() (map[string]any, error) {
	if !c.paired() {
		return nil, errors.New(T("questo computer non è collegato a un NAS"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c.pushOnce(ctx)
	select {
	case c.pullReset <- struct{}{}:
	default:
	}
	var ping map[string]any
	err := c.getJSON(ctx, "/api/v1/ping", nil, &ping)
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := 0
	for _, st := range c.st.Files {
		if st.Pending != "" {
			pending++
		}
	}
	if err == nil && pending == 0 {
		c.lastSync = time.Now()
	}
	return map[string]any{"online": err == nil, "pending": pending, "lastSync": c.lastSync}, nil
}

// ownEntryLocked: la revisione e è stata scritta da questo computer.
func (c *Client) ownEntryLocked(e *Entry) bool {
	return c.myDev != "" && e.Rev > 0 && e.Dev == c.myDev
}
