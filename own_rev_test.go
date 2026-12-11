package main

import (
	"strings"
	"testing"
)

// Un invio riuscito sul NAS la cui risposta va persa (Wi-Fi che cade) lascia il computer
// convinto di non averlo fatto. Se intanto il file cambia ancora (una copia del Finder in
// corso), la revisione sul NAS è "diversa" ma è sua: non è un conflitto, la versione nuova
// va semplicemente sopra.
func TestOwnLostRevisionIsNotConflict(t *testing.T) {
	_, a, b := twoOpen(t)
	writeWork(t, a, "Foto/video.mov", "prima parte")
	waitFor(t, "invio", func() bool { return pendingCount(a) == 0 })
	waitFor(t, "arrivo su B", func() bool { return readWork(b, "Foto/video.mov") == "prima parte" })

	// risposta persa: A non sa della revisione 1; nel frattempo il file è cresciuto
	writeWork(t, a, "Foto/video.mov", "prima parte e seconda parte")
	a.mu.Lock()
	a.scanLocked(false)
	for _, st := range a.st.Files {
		if st.Pending == "put" {
			st.Rev = 0
		}
	}
	a.st.Seq = 0 // e il pull la rivede: entrambe le strade devono riconoscerla come propria
	a.mu.Unlock()
	a.kick()

	waitFor(t, "allineati", func() bool {
		return pendingCount(a) == 0 && readWork(b, "Foto/video.mov") == "prima parte e seconda parte"
	})
	for _, c := range []*Client{a, b} {
		for _, f := range listWork(c) {
			if strings.Contains(f, "conflitto") {
				t.Fatalf("copia di conflitto per un file scritto solo da A: %s", f)
			}
		}
	}
	if got := readWork(a, "Foto/video.mov"); got != "prima parte e seconda parte" {
		t.Fatalf("A: %q", got)
	}
	a.mu.Lock()
	n := len(a.st.Conflicts)
	a.mu.Unlock()
	if n != 0 {
		t.Fatalf("conflitti registrati: %d", n)
	}
}

// makeConflict fa modificare lo stesso file ad A e B con il NAS spento e restituisce il
// computer che ha registrato il conflitto, con il conflitto.
func makeConflict(t *testing.T, env *testEnv, a, b *Client, rel string) (*Client, conflictRec) {
	t.Helper()
	writeWork(t, a, rel, "base")
	waitFor(t, "base su B", func() bool { return readWork(b, rel) == "base" })
	env.down.Store(true)
	writeWork(t, a, rel, "versione A")
	writeWork(t, b, rel, "versione B")
	waitFor(t, "modifiche in coda", func() bool { return pendingCount(a) == 1 && pendingCount(b) == 1 })
	env.down.Store(false)
	var got *Client
	var rec conflictRec
	waitFor(t, "conflitto registrato", func() bool {
		for _, c := range []*Client{a, b} {
			c.mu.Lock()
			n := len(c.st.Conflicts)
			if n > 0 {
				got, rec = c, c.st.Conflicts[n-1]
			}
			c.mu.Unlock()
		}
		return got != nil && pendingCount(a) == 0 && pendingCount(b) == 0
	})
	return got, rec
}

func conflictFiles(c *Client) []string {
	var out []string
	for _, f := range listWork(c) {
		if strings.Contains(f, "conflitto") {
			out = append(out, f)
		}
	}
	return out
}

// I conflitti restano finché l'utente non sceglie, anche a cassaforte chiusa (senza nomi in
// chiaro), e le tre scelte fanno quello che dicono.
func TestConflictChoices(t *testing.T) {
	env, a, b := twoOpen(t)
	other := func(c *Client) *Client {
		if c == a {
			return b
		}
		return a
	}

	// «Tieni l'altra»: la copia sparisce ovunque, l'originale resta quello dell'altro
	c, rec := makeConflict(t, env, a, b, "uno.txt")
	theirs := readWork(c, "uno.txt")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	items := c.Status()["conflicts"].([]conflictItem)
	if len(items) != 1 || items[0].ID != rec.Copy || items[0].Copy != "" {
		t.Fatalf("a cassaforte chiusa: %+v", items)
	}
	if err := c.ResolveConflict(rec.Copy, conflictTheirs); err == nil {
		t.Fatal("scelta accettata a cassaforte chiusa")
	}
	if err := c.Open(dirPw); err != nil {
		t.Fatal(err)
	}
	if it := c.Status()["conflicts"].([]conflictItem); len(it) != 1 || it[0].Orig != "uno.txt" || !strings.Contains(it[0].Copy, "conflitto") {
		t.Fatalf("dopo la riapertura: %+v", it)
	}
	if err := c.ResolveConflict(rec.Copy, conflictTheirs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "copia cancellata ovunque", func() bool {
		return len(conflictFiles(a)) == 0 && len(conflictFiles(b)) == 0 && pendingCount(c) == 0
	})
	if got := readWork(c, "uno.txt"); got != theirs {
		t.Fatalf("originale: %q, atteso %q", got, theirs)
	}

	// «Tieni la mia»: la versione di questo computer diventa l'originale, anche sull'altro
	c, rec = makeConflict(t, env, a, b, "due.txt")
	mine := readWork(c, conflictFiles(c)[0])
	if err := c.ResolveConflict(rec.Copy, conflictMine); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "la mia versione ovunque", func() bool {
		return readWork(other(c), "due.txt") == mine && len(conflictFiles(a)) == 0 && len(conflictFiles(b)) == 0
	})

	// «Tienile entrambe»: restano i due file, sparisce solo l'avviso
	c, rec = makeConflict(t, env, a, b, "tre.txt")
	if err := c.ResolveConflict(rec.Copy, conflictBoth); err != nil {
		t.Fatal(err)
	}
	if len(conflictFiles(c)) != 1 {
		t.Fatalf("copie: %v", conflictFiles(c))
	}
	c.mu.Lock()
	n := len(c.st.Conflicts)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("conflitti rimasti: %d", n)
	}
}
