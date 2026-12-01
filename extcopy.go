package main

// Copia su disco esterno: una copia cifrata della cassaforte che il NAS non può toccare.
//
// Il NAS ha le credenziali di Google Drive, quindi un NAS rotto o compromesso può rovinare
// anche il backup su Drive. Questa copia la fa il computer, su una cartella scelta da te (una
// chiavetta o un disco USB): dopo la copia il disco si stacca e resta fuori dalla portata di
// tutto il resto.
//
// Nella cartella scelta si crea "Encluca-copia" con:
//   vault/                file cifrati (la copia locale del computer, formato rclone crypt)
//   _versioni/<data>/     file sostituiti o spariti rispetto alla copia precedente
//   encluca-vault.json    parametri della cassaforte (il "salt")
//   LEGGIMI-RECUPERO.txt  come recuperare i file con rclone, anche senza encluca
//   .encluca-copia.json   elenco di ciò che è stato copiato, per copiare solo le differenze
//
// La copia non cancella mai niente: ciò che cambia o sparisce va in _versioni. Si copia solo
// materiale già cifrato, quindi non serve la password e la cassaforte può essere chiusa.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	extCopyFolder   = "Encluca-copia"
	extCopyManifest = ".encluca-copia.json"
	extCopyRemind   = 30 * 24 * time.Hour // dopo quanto la pagina ricorda di rifare la copia
)

type extManifest struct {
	V     int                     `json:"v"`
	Salt  string                  `json:"salt"`
	Files map[string]extFileState `json:"files"`
	Dirs  map[string]bool         `json:"dirs,omitempty"`
	Last  time.Time               `json:"last"`
}

type extFileState struct {
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
	SHA   string `json:"sha"`
}

type extCopyState struct {
	running bool
	prog    *progress
	err     string
	info    string
}

const extCopyReadme = `Encluca - copia cifrata su disco esterno
==========================================

Questa cartella contiene una copia CIFRATA della tua cassaforte, fatta da un computer.

- vault/              file cifrati (formato rclone crypt, nomi cifrati)
- _versioni/          file cambiati o spariti rispetto alle copie precedenti, per data
- encluca-vault.json  parametri pubblici della cassaforte (contiene il "salt")

Ripopolare un NAS nuovo: metti nella cartella dati del NAS la cartella vault e il file
encluca-vault.json rinominato vault-meta.json, prima di avviarlo (LEGGIMI, "Se il NAS si rompe").

Recupero senza Encluca, con rclone (https://rclone.org):
  rclone config create encluca-recupero crypt \
    remote=/percorso/di/Encluca-copia/vault \
    filename_encryption=standard directory_name_encryption=true \
    password="$(rclone obscure 'LA-TUA-PASSWORD')" \
    password2="$(rclone obscure 'IL-SALT-DI-encluca-vault.json')"
  rclone copy encluca-recupero: ./recuperati
`

// within dice se p è dentro dir (o coincide).
func within(p, dir string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (c *Client) extCopyStatusLocked() map[string]any {
	r := &c.extCopy
	return map[string]any{
		"running": r.running, "progress": r.prog.snapshot(), "error": r.err, "info": r.info,
		"dir": c.cfg.ExtCopyDir, "last": c.cfg.ExtCopyAt,
	}
}

// StartExtCopy avvia in background la copia cifrata della cassaforte nella cartella dest.
func (c *Client) StartExtCopy(dest string) error {
	dest = strings.TrimSpace(dest)
	if dest == "" || !filepath.IsAbs(dest) {
		return errors.New(T("indica il percorso completo della cartella del disco esterno"))
	}
	dest = filepath.Clean(dest)
	info, err := os.Stat(dest)
	if err != nil || !info.IsDir() {
		return fmt.Errorf(T("la cartella %s non esiste: il disco esterno è collegato?"), dest)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.extCopy.running {
		return errors.New(T("copia già in corso"))
	}
	for _, d := range []string{c.dir, c.cfg.WorkDir} {
		if within(dest, d) || within(d, dest) {
			return errors.New(T("scegli una cartella su un disco esterno, fuori dalle cartelle di encluca"))
		}
	}
	if _, err := os.Stat(c.metaCache()); err != nil {
		return errors.New(T("questo computer non ha ancora aperto la cassaforte: non c'è niente da copiare"))
	}
	c.cfg.ExtCopyDir = dest
	saveJSON(c.cfgPath(), &c.cfg)
	c.extCopy = extCopyState{running: true, prog: &progress{}}
	go c.runExtCopy(dest)
	return nil
}

func (c *Client) runExtCopy(dest string) {
	root := filepath.Join(dest, extCopyFolder)
	c.log.Printf(T("Copia su disco esterno in %s avviata"), root)
	n, moved, err := c.extCopyRun(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.extCopy.running = false
	c.extCopy.prog = nil
	if err != nil {
		c.extCopy.err = err.Error()
		c.log.Printf(T("Copia su disco esterno non riuscita: %v"), err)
		return
	}
	c.cfg.ExtCopyAt = time.Now()
	saveJSON(c.cfgPath(), &c.cfg)
	c.extCopy.info = fmt.Sprintf(T("Copia completata in %s: %d file copiati, %d spostati in _versioni. Ora puoi scollegare il disco"), root, n, moved)
	c.log.Print(c.extCopy.info)
}

// copyFileHash copia src in dst (passando da un file temporaneo) e restituisce dimensione,
// data di modifica di src letta dal file aperto, e SHA-256 del contenuto copiato.
func copyFileHash(src, dst string) (int64, int64, string, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, 0, "", err
	}
	defer in.Close()
	mt := fileModTime(in).UnixNano()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, 0, "", err
	}
	tmp := dst + ".tmp-encluca"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, 0, "", err
	}
	hs := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hs), in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
		return 0, 0, "", err
	}
	return n, mt, hex.EncodeToString(hs.Sum(nil)), nil
}

// moveAside sposta p in verDir mantenendo il percorso relativo rel (niente si cancella).
func moveAside(p, verDir, rel string) error {
	dst := filepath.Join(verDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	err := os.Rename(p, dst)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (c *Client) extCopyRun(root string) (copied, moved int, err error) {
	meta, err := os.ReadFile(c.metaCache())
	if err != nil {
		return 0, 0, err
	}
	var vm vaultMeta
	if err := json.Unmarshal(meta, &vm); err != nil || vm.Salt == "" {
		return 0, 0, errors.New(T("parametri della cassaforte non validi su questo computer"))
	}
	if err := os.MkdirAll(filepath.Join(root, "vault"), 0o700); err != nil {
		return 0, 0, err
	}
	manPath := filepath.Join(root, extCopyManifest)
	var man extManifest
	if loadJSON(manPath, &man) == nil && man.Salt != "" && man.Salt != vm.Salt {
		return 0, 0, fmt.Errorf(T("%s contiene la copia di un'altra cassaforte: scegli un'altra cartella"), root)
	}
	if man.Files == nil {
		man.Files = map[string]extFileState{}
	}
	if man.Dirs == nil {
		man.Dirs = map[string]bool{}
	}
	man.V, man.Salt = 1, vm.Salt
	verDir := filepath.Join(root, "_versioni", time.Now().Format("2006-01-02_150405"))
	aside := func(p, rel string) error {
		moved++
		return moveAside(p, verDir, rel)
	}

	// parametri della cassaforte e istruzioni
	metaDst := filepath.Join(root, "encluca-vault.json")
	if old, rerr := os.ReadFile(metaDst); rerr == nil && string(old) != string(meta) {
		if err := aside(metaDst, "encluca-vault.json"); err != nil {
			return copied, moved, err
		}
	}
	if err := writeFileAtomic(metaDst, meta, 0o600); err != nil {
		return copied, moved, err
	}
	if err := writeFileAtomic(filepath.Join(root, "LEGGIMI-RECUPERO.txt"), []byte(extCopyReadme), 0o600); err != nil {
		return copied, moved, err
	}

	// cosa c'è da copiare: la copia cifrata del computer e le cartelle vuote (solo nello stato)
	mirror := c.mirrorDir()
	type item struct {
		rel      string
		size, mt int64
	}
	var items []item
	var total int64
	err = filepath.WalkDir(mirror, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // sparito durante la visita
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(mirror, p)
		rel = filepath.ToSlash(rel)
		if !validEncPath(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		items = append(items, item{rel, info.Size(), info.ModTime().UnixNano()})
		total += info.Size()
		return nil
	})
	if err != nil {
		return copied, moved, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	dirs := map[string]bool{}
	c.mu.Lock()
	for p, st := range c.st.Files {
		if st.Dir && !st.Del && validEncPath(p) {
			dirs[p] = true
		}
	}
	if c.extCopy.prog != nil {
		c.extCopy.prog.Total, c.extCopy.prog.TotalBytes = len(items), total
	}
	c.mu.Unlock()
	advance := func(size int64) {
		c.mu.Lock()
		if c.extCopy.prog != nil {
			c.extCopy.prog.Done++
			c.extCopy.prog.DoneBytes += size
		}
		c.mu.Unlock()
	}

	live := map[string]bool{}
	saved := 0
	defer func() {
		man.Last = time.Now()
		if serr := saveJSON(manPath, &man); err == nil {
			err = serr
		}
	}()
	for _, it := range items {
		live[it.rel] = true
		dst := filepath.Join(root, "vault", filepath.FromSlash(it.rel))
		m, known := man.Files[it.rel]
		if known && m.Size == it.size && m.MTime == it.mt {
			if di, serr := os.Stat(dst); serr == nil && di.Size() == it.size {
				advance(it.size)
				continue // invariato dall'ultima copia
			}
		}
		if _, serr := os.Lstat(dst); serr == nil {
			if err = aside(dst, it.rel); err != nil {
				return
			}
		}
		size, mt, sum, cerr := copyFileHash(filepath.Join(mirror, filepath.FromSlash(it.rel)), dst)
		if errors.Is(cerr, fs.ErrNotExist) {
			delete(man.Files, it.rel) // cancellato durante la copia: lo vedrà la prossima
			delete(live, it.rel)
			advance(it.size)
			continue
		}
		if cerr != nil {
			return copied, moved, cerr
		}
		man.Files[it.rel] = extFileState{Size: size, MTime: mt, SHA: sum}
		copied++
		advance(it.size)
		if saved++; saved%50 == 0 {
			saveJSON(manPath, &man)
		}
	}
	// file non più nella cassaforte: in _versioni, non cancellati
	for rel := range man.Files {
		if live[rel] {
			continue
		}
		if err = aside(filepath.Join(root, "vault", filepath.FromSlash(rel)), rel); err != nil {
			return
		}
		delete(man.Files, rel)
	}
	// cartelle vuote della cassaforte; le altre cartelle rimaste vuote (i file sono finiti in
	// _versioni) si tolgono: in vault/ una cartella vuota vuol dire "cartella vuota della cassaforte"
	for rel := range dirs {
		if err = os.MkdirAll(filepath.Join(root, "vault", filepath.FromSlash(rel)), 0o700); err != nil {
			return
		}
	}
	vroot := filepath.Join(root, "vault")
	var all []string
	filepath.WalkDir(vroot, func(p string, d fs.DirEntry, werr error) error {
		if werr == nil && d.IsDir() && p != vroot {
			all = append(all, p)
		}
		return nil
	})
	sort.Slice(all, func(i, j int) bool { return len(all[i]) > len(all[j]) })
	for _, p := range all {
		rel, _ := filepath.Rel(vroot, p)
		if !dirs[filepath.ToSlash(rel)] {
			os.Remove(p) // solo se vuota
		}
	}
	man.Dirs = dirs
	return copied, moved, nil
}
