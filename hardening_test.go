package main

import (
	"net/http"
	"strings"
	"testing"
)

// Verifica di sicurezza finale: le azioni dell'amministratore non si attivano con una GET.
// Il cookie è SameSite=Strict, ma le altre app sullo stesso NAS (stesso indirizzo, altra porta)
// sono "stesso sito": una loro pagina potrebbe far partire una GET con il cookie, per esempio
// con un'immagine, e scollegare Google Drive senza che nessuno se ne accorga.
func TestAdminActionsRefuseGET(t *testing.T) {
	env := newTestEnv(t)
	admin := adminClient(t, env)
	env.hub.mu.Lock()
	env.hub.cfg.GDrive.RefreshToken = "tok"
	env.hub.cfg.BrowseEnabled = true
	env.hub.mu.Unlock()
	for _, p := range []string{
		"/admin/api/gdrive/disconnect", "/admin/api/gdrive/run", "/admin/api/gdrive/auth",
		"/admin/api/gdrive/config", "/admin/api/browse", "/admin/api/lang", "/admin/api/logout",
		"/admin/api/password", "/admin/api/devices", "/admin/api/trash/restore",
		"/admin/api/ca/activate", "/admin/api/ca/hosts", "/admin/api/ca/rotate",
		"/admin/api/versions/config", "/admin/api/versions/restore-at",
		"/admin/api/vault/versions/restore",
	} {
		if code, body := get(t, admin, env.srv.URL+p); code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d %s, atteso 405", p, code, body)
		}
	}
	env.hub.mu.Lock()
	tok, browse := env.hub.cfg.GDrive.RefreshToken, env.hub.cfg.BrowseEnabled
	env.hub.mu.Unlock()
	if tok != "tok" || !browse {
		t.Fatalf("una GET ha cambiato la configurazione: token %q, esplorazione %v", tok, browse)
	}
	// la sessione è ancora valida (la GET di logout non l'ha chiusa) e le letture funzionano
	for _, p := range []string{"/admin/api/status", "/admin/api/vault/list", "/admin/api/vault/meta"} {
		if code, body := get(t, admin, env.srv.URL+p); code == http.StatusMethodNotAllowed || code == http.StatusUnauthorized {
			t.Errorf("GET %s: %d %s", p, code, body)
		}
	}
}

// Con il disco del NAS quasi pieno l'hub rifiuta i nuovi file invece di riempirlo del tutto:
// a disco pieno non riuscirebbe più a salvare l'indice, il cestino e le versioni.
func TestUploadRefusedWhenDiskAlmostFull(t *testing.T) {
	env := newTestEnv(t)
	tok := env.deviceToken("PC")
	old := diskFree
	t.Cleanup(func() { diskFree = old })
	diskFree = func(string) (uint64, bool) { return minFreeSpace + 10, true }

	code, body := env.apiCall(t, http.MethodPut, "/api/v1/file?p=abc&base=0", tok, "2", strings.NewReader(strings.Repeat("x", 100)))
	if code != http.StatusInsufficientStorage {
		t.Fatalf("upload con disco pieno: %d %s, atteso 507", code, body)
	}
	env.hub.mu.Lock()
	_, stored := env.hub.idx.Entries["abc"]
	env.hub.mu.Unlock()
	if stored {
		t.Fatal("il file è stato registrato nonostante il disco pieno")
	}
	// con spazio sufficiente l'invio riesce; se lo spazio non si sa, non si blocca nulla
	diskFree = func(string) (uint64, bool) { return 0, false }
	if code, body := env.apiCall(t, http.MethodPut, "/api/v1/file?p=abc&base=0", tok, "2", strings.NewReader("ciao")); code != 200 {
		t.Fatalf("upload con spazio non noto: %d %s", code, body)
	}
}
