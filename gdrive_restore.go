package main

// Ripristino di un NAS nuovo dal backup su Google Drive (LEGGIMI, "Se il NAS si rompe").
//
// Si può fare solo su un NAS senza cassaforte e con la cartella vault vuota: i file cifrati di
// Drive (cartella vault) e i parametri della cassaforte (encluca-vault.json) vengono scaricati in
// una cartella temporanea e, solo a download completo, messi al loro posto. I metadati si
// scrivono per ultimi: finché mancano, il NAS resta "senza cassaforte" e il ripristino si può
// ripetere. Alla fine lo stato del backup punta alla cartella di Drive da cui si è ripartiti,
// così il backup successivo continua lì, senza ricaricare tutto in una cartella nuova.
//
// Con lo scope drive.file l'app vede solo i file creati con lo stesso Client ID OAuth: se il NAS
// nuovo usa un Client ID diverso da quello vecchio, la cartella non si trova.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type gdItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
	Modified string `json:"modifiedTime"`
}

// listChildren elenca tutto il contenuto (non nel cestino) della cartella parent.
func (g *GDrive) listChildren(ctx context.Context, c GDriveConfig, parent, extra string) ([]gdItem, error) {
	esc := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	q := fmt.Sprintf("'%s' in parents and trashed = false", esc.Replace(parent))
	if extra != "" {
		q += " and " + extra
	}
	var all []gdItem
	tok := ""
	for {
		u := gDriveAPI + "/files?pageSize=1000&fields=nextPageToken,files(id,name,mimeType,modifiedTime)&q=" + url.QueryEscape(q)
		if tok != "" {
			u += "&pageToken=" + url.QueryEscape(tok)
		}
		var out struct {
			Next  string   `json:"nextPageToken"`
			Files []gdItem `json:"files"`
		}
		if err := g.jsonCall(ctx, c, http.MethodGet, u, nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Files...)
		if out.Next == "" {
			return all, nil
		}
		tok = out.Next
	}
}

// download scrive in dst il contenuto del file id e ne restituisce lo SHA-256.
func (g *GDrive) download(ctx context.Context, c GDriveConfig, id, dst string) (string, int64, error) {
	tok, err := g.token(ctx, c)
	if err != nil {
		return "", 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gDriveAPI+"/files/"+url.PathEscape(id)+"?alt=media", nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := g.httpc.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusUnauthorized {
			g.mu.Lock()
			g.access = ""
			g.mu.Unlock()
		}
		return "", 0, &apiError{resp.StatusCode, strings.TrimSpace(string(b))}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", 0, err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	hs := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hs), resp.Body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hs.Sum(nil)), n, nil
}

// restoreBlockedLocked dice perché su questo NAS non si può ripristinare (h.mu già preso), o "".
func (h *Hub) restoreBlockedLocked() string {
	if _, err := os.Stat(h.metaPath()); err == nil {
		return T("questo NAS ha già una cassaforte: il ripristino si fa solo su un NAS nuovo")
	}
	for _, e := range h.idx.Entries {
		if !e.Del {
			return T("questo NAS contiene già dei file: il ripristino si fa solo su un NAS vuoto")
		}
	}
	return ""
}

// startRestore avvia il ripristino da Drive in background.
func (g *GDrive) startRestore() error {
	c := g.cfg()
	if c.RefreshToken == "" {
		return errors.New(T("Google Drive non è ancora autorizzato"))
	}
	g.h.mu.Lock()
	why := g.h.restoreBlockedLocked()
	g.h.mu.Unlock()
	if why != "" {
		return errors.New(why)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.restoring {
		return errors.New(T("ripristino già in corso"))
	}
	if g.running {
		return errors.New(T("backup in corso: riprova tra poco"))
	}
	g.restoring, g.restoreErr, g.restoreInfo = true, "", ""
	g.prog = &progress{}
	go g.runRestore(c)
	return nil
}

func (g *GDrive) runRestore(c GDriveConfig) {
	g.h.log.Printf(T("Ripristino da Google Drive (cartella %q) avviato"), c.FolderName)
	n, err := g.restore(context.Background(), c)
	g.mu.Lock()
	g.restoring = false
	g.prog = nil
	if err != nil {
		g.restoreErr = err.Error()
		g.h.log.Printf(T("Ripristino da Google Drive fallito: %v"), err)
	} else {
		g.restoreInfo = fmt.Sprintf(T("Ripristinati %d file da Google Drive"), n)
		g.h.log.Print(g.restoreInfo)
	}
	g.mu.Unlock()
}

// restore scarica il backup e ripopola il NAS. Restituisce il numero di file ripristinati.
func (g *GDrive) restore(ctx context.Context, c GDriveConfig) (int, error) {
	// 1. la cartella di backup: quella con il nome configurato che contiene encluca-vault.json
	roots, err := g.listChildren(ctx, c, "root", fmt.Sprintf("name = '%s' and mimeType = '%s'", strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(c.FolderName), folderMime))
	if err != nil {
		return 0, err
	}
	var rootID, metaID, readmeID, vaultID, versionsID, best string
	for _, r := range roots {
		kids, err := g.listChildren(ctx, c, r.ID, "")
		if err != nil {
			return 0, err
		}
		var m, rd, v, ver, mod string
		for _, k := range kids {
			switch {
			case k.Name == "encluca-vault.json" && k.MimeType != folderMime:
				m, mod = k.ID, k.Modified
			case k.Name == "LEGGIMI-RECUPERO.txt" && k.MimeType != folderMime:
				rd = k.ID
			case k.Name == "vault" && k.MimeType == folderMime:
				v = k.ID
			case k.Name == "_versioni" && k.MimeType == folderMime:
				ver = k.ID
			}
		}
		// più cartelle valide con lo stesso nome: si sceglie quella aggiornata per ultima
		if m != "" && v != "" && (rootID == "" || mod > best) {
			rootID, metaID, readmeID, vaultID, versionsID, best = r.ID, m, rd, v, ver, mod
		}
	}
	if rootID == "" {
		return 0, fmt.Errorf(T("su Google Drive non trovo una cartella %q con un backup di encluca. Se il backup è stato fatto con un altro Client ID OAuth, l'app non lo vede: usa lo stesso Client ID del NAS precedente, oppure ripristina da un computer"), c.FolderName)
	}
	if len(roots) > 1 {
		g.h.log.Printf(T("Su Google Drive ci sono %d cartelle %q: uso quella aggiornata per ultima"), len(roots), c.FolderName)
	}

	// 2. download in una cartella temporanea
	stage, err := os.MkdirTemp(g.h.tmpDir(), "restore-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(stage)
	metaSHA, _, err := g.download(ctx, c, metaID, filepath.Join(stage, "vault-meta.json"))
	if err != nil {
		return 0, err
	}
	meta, err := os.ReadFile(filepath.Join(stage, "vault-meta.json"))
	if err != nil {
		return 0, err
	}
	var vm vaultMeta
	if err := json.Unmarshal(meta, &vm); err != nil || vm.Salt == "" {
		return 0, errors.New(T("encluca-vault.json su Google Drive non è valido"))
	}

	st := gdState{RootID: rootID, VaultID: vaultID, VersionsID: versionsID, MetaID: metaID, MetaSHA: metaSHA, ReadmeID: readmeID,
		Folders: map[string]string{}, Files: map[string]*gdFile{}, Dirs: map[string]bool{}}
	type job struct{ id, rel, parent string }
	var jobs []job
	// visita delle cartelle (in ampiezza), con i nomi cifrati come percorso
	type dir struct{ id, rel string }
	queue := []dir{{vaultID, ""}}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		kids, err := g.listChildren(ctx, c, d.id, "")
		if err != nil {
			return 0, err
		}
		if len(kids) == 0 && d.rel != "" {
			st.Dirs[d.rel] = true // cartella vuota della cassaforte
			if err := os.MkdirAll(filepath.Join(stage, "vault", filepath.FromSlash(d.rel)), 0o700); err != nil {
				return 0, err
			}
		}
		seen := map[string]bool{}
		for _, k := range kids {
			rel := k.Name
			if d.rel != "" {
				rel = d.rel + "/" + k.Name
			}
			if !validEncPath(rel) || strings.Contains(k.Name, "/") {
				g.h.log.Printf(T("Ripristino: ignorato %q su Drive (non è un nome cifrato di encluca)"), k.Name)
				continue
			}
			if seen[k.Name] {
				return 0, fmt.Errorf(T("su Google Drive ci sono due elementi %q nella stessa cartella: risolvi a mano prima di ripristinare"), rel)
			}
			seen[k.Name] = true
			if k.MimeType == folderMime {
				st.Folders[vaultID+"|"+rel] = k.ID
				queue = append(queue, dir{k.ID, rel})
			} else {
				jobs = append(jobs, job{k.ID, rel, d.id})
			}
		}
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].rel < jobs[j].rel })
	g.mu.Lock()
	if g.prog != nil {
		g.prog.Total = len(jobs)
	}
	g.mu.Unlock()
	for _, j := range jobs {
		sum, size, err := g.download(ctx, c, j.id, filepath.Join(stage, "vault", filepath.FromSlash(j.rel)))
		if err != nil {
			return 0, fmt.Errorf("%s: %w", j.rel, err)
		}
		st.Files[j.rel] = &gdFile{ID: j.id, SHA: sum, Parent: j.parent}
		g.mu.Lock()
		if g.prog != nil {
			g.prog.Done++
			g.prog.DoneBytes += size
		}
		g.mu.Unlock()
	}
	os.MkdirAll(filepath.Join(stage, "vault"), 0o700)
	if st.VersionsID == "" {
		if st.VersionsID, err = g.createFolder(ctx, c, "_versioni", rootID); err != nil {
			return 0, err
		}
	}

	// 3. al loro posto: prima i file, poi l'indice, per ultimi i metadati
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	if why := g.h.restoreBlockedLocked(); why != "" {
		return 0, errors.New(why) // nel frattempo qualcuno ha creato una cassaforte
	}
	old := g.h.vaultDir() + ".prima-del-ripristino-" + time.Now().Format("20060102-150405")
	if err := os.Rename(g.h.vaultDir(), old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	if err := os.Rename(filepath.Join(stage, "vault"), g.h.vaultDir()); err != nil {
		os.Rename(old, g.h.vaultDir())
		return 0, err
	}
	if hasFiles(old) {
		g.h.log.Printf(T("Ripristino: il contenuto precedente della cartella vault è stato spostato in %s"), old)
	} else {
		os.RemoveAll(old) // solo cartelle vuote (vedi restoreBlockedLocked)
	}
	// l'indice si ricostruisce dai file, ma i numeri di sequenza ripartono da quelli già dati:
	// un computer collegato a questo NAS vuoto potrebbe averne già visto qualcuno
	oldSeq := g.h.idx.Seq
	if err := g.h.rebuildIndex(); err != nil {
		return 0, err
	}
	if oldSeq > 0 {
		for _, e := range g.h.idx.Entries {
			e.Seq += oldSeq
		}
		g.h.idx.Seq += oldSeq
		if err := g.h.saveIndex(); err != nil {
			return 0, err
		}
	}
	if err := writeFileAtomic(g.h.metaPath(), meta, 0o600); err != nil {
		return 0, err
	}
	g.mu.Lock()
	st.Clean = true
	g.st = st
	g.saveState()
	g.mu.Unlock()
	g.h.broadcast()
	return len(jobs), nil
}

// apiRestore: POST avvia il ripristino da Drive.
func (g *GDrive) apiRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, T("metodo non ammesso"))
		return
	}
	if err := g.startRestore(); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
