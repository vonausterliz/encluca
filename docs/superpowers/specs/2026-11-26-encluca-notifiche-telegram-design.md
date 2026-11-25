# encluca 0.2.14 — Notifiche di sicurezza su Telegram

Data: 2026-11-26 · Stato: in approvazione

## Perché

Luca vuole un **allarme di sicurezza** sul telefono Android: sapere subito se qualcuno apre la
cassaforte, la modifica o tocca la configurazione senza che lui lo sappia. Il canale è Telegram
(un bot suo). Non è un registro delle attività: **nei messaggi non compaiono mai nomi di file o
cartelle** (Telegram vedrebbe in chiaro quello che encluca nasconde a NAS e Drive).

## Obiettivi

- L'hub (NAS) invia messaggi a una chat Telegram per gli eventi elencati sotto.
- La configurazione si fa **una volta sola, sul NAS**, dalla sua pagina; i PC non hanno niente da configurare.
- Funziona anche con PC che restano scollegati per un po': aperture avvenute offline vengono segnalate alla riconnessione.

## Non obiettivi

- Nomi di file/cartelle nei messaggi (scelta esplicita di Luca).
- Altri canali (email, ntfy, webhook generico).
- Interruttori per singolo evento: in questa versione si attiva o disattiva tutto insieme.
- Difesa da un client compromesso che mente sul proprio stato: chi controlla il PC con la cassaforte aperta ha già i file in chiaro.
- Notifiche sul PC (esistono già quelle del desktop).

## Anti-obiettivi (sarebbe un fallimento anche se "funziona")

- **Raffiche di messaggi**: una copia di mille file non deve produrre mille notifiche; l'aggiornamento dell'hub o di un client non deve produrre allarmi falsi.
- **La sincronizzazione rallenta o si blocca** perché Telegram è lento o irraggiungibile.
- **Il token del bot trapela**: nel registro dell'hub, nei messaggi d'errore, nella pagina, nelle risposte API. Attenzione: l'URL dell'API Telegram contiene il token (`/bot<TOKEN>/sendMessage`) e gli errori di `net/http` riportano l'URL.

## Vincoli

- Go, nessuna libreria nuova: l'API Bot di Telegram è una POST HTTPS JSON a `https://api.telegram.org/bot<TOKEN>/sendMessage` (`chat_id`, `text`).
- L'hub esce già su internet (Google Drive, controllo versioni), quindi raggiunge `api.telegram.org`.
- Lingua dei messaggi: quella dell'hub (`cfg.Lang`, funzione `T()`), testi IT/EN come il resto.
- Compatibilità: client vecchi (senza la nuova intestazione) restano accettati; per loro semplicemente non ci sono eventi aperta/chiusa.

## Approcci considerati (aperta/chiusa)

Il NAS non sa quando la cassaforte viene aperta: succede solo sul PC. Tre modi per dirglielo:

1. **Intestazione di stato** `X-Encluca-Vault: open` su ogni richiesta (come `X-Encluca-Version`). Poco codice e autocorrettiva, ma perde aperture+chiusure avvenute offline e l'orario è quello di rilevazione.
2. **Coda di eventi sul PC** + `POST /api/v1/event`. Orari esatti e nessuna perdita, ma più codice e un file in più sul PC.
3. **Stato + contatore + orario** nell'intestazione. **Scelto da Luca.** Codice della 1, quasi tutti i vantaggi della 2: il contatore rivela le aperture avvenute offline, l'orario è quello reale.

Invio: chiamata diretta all'API Bot dall'hub (unica strada sensata: ntfy non è Telegram, gli avvisi di TrueNAS non sono raggiungibili dal container).

## Eventi e messaggi

Ogni messaggio inizia con un'emoji e contiene: nome del dispositivo (o IP per eventi dell'amministrazione), orario locale dell'hub (`HH:MM`, con data se non è oggi), conteggi. Esempi in italiano:

| Evento | Origine | Messaggio |
|---|---|---|
| Cassaforte aperta | client (intestazione) | `🔓 Cassaforte aperta su lcn9000 alle 23:52` |
| Aperture avvenute offline | client (contatore) | `🔓 … (+2 aperture mentre era scollegato)` |
| Cassaforte chiusa | client | `🔒 Cassaforte chiusa su lcn9000 alle 00:10` |
| Aperta e chiusa offline | client | `🔓🔒 lcn9000: cassaforte aperta e chiusa 1 volta mentre era scollegato (ultima chiusura 14:30)` |
| Modifiche ai file | hub (`apiFile`, `apiEntry`) | `📥 lcn9000: 12 elementi modificati, 3 eliminati (23:50–23:52)` |
| Eliminazioni di massa bloccate | client (intestazione) | `🛑 lcn9000: 140 eliminazioni bloccate in attesa di conferma` (anche per quelle ricevute) |
| Codice di collegamento creato | hub | `🔑 Creato un codice di collegamento per «portatile» (scade il 27/11 00:05)` |
| Nuovo dispositivo collegato | hub (`apiPair` riuscito) | `🆕 Nuovo dispositivo collegato: portatile (192.168.5.30)` |
| Dispositivo rimosso | hub | `➖ Dispositivo rimosso: portatile` |
| Accesso all'amministrazione | hub (`adminLogin` riuscito) | `👤 Accesso alla pagina del NAS da 192.168.5.20` |
| Tentativi falliti | hub (limitatore) | `⚠️ Tentativi falliti ripetuti da 192.168.5.99 (ultimo: password della pagina del NAS): IP bloccato` |
| Ripristini dalla pagina del NAS | hub (cestino `trash.go:181`, `restore-at` `versions.go:352`, ripristino versione `versions.go:403`) | `♻️ Ripristinati 8 elementi dal cestino dalla pagina del NAS (192.168.5.20)` / `⏪ Cassaforte riportata al 25/11 18:00 dalla pagina del NAS (…)` |
| Cassaforte sfogliata dal NAS | hub (`withBrowse`), **una volta per sessione di amministrazione**, alla prima richiesta | `🔓 Cassaforte sfogliata dalla pagina del NAS da 192.168.5.20` |
| Configurazione sensibile cambiata | hub: password del NAS, sfoglia attivato/disattivato, CA rigenerata, `ca/activate`, `ca/hosts`, `gdrive/config`, `gdrive/disconnect`, `versions/config` (`hub.go:957-977`) | `⚙️ Password del NAS cambiata` / `⚙️ Backup su Google Drive scollegato` / … |
| Notifiche disattivate o cambiate | hub | `🔕 Notifiche Telegram disattivate dalla pagina del NAS (192.168.5.20)`, inviato **alla vecchia chat prima** di applicare la modifica |

## Il segnale dal client

Intestazione su ogni richiesta del client all'hub (impostata accanto a `X-Encluca-Version`, `client.go:333`):

```
X-Encluca-Vault: open; n=42; t=1764111111; md=0; mr=0
```

- `open|closed`: stato attuale.
- `n`: contatore delle aperture, monotono, salvato in `clientState` (nuovo campo, persiste nel file di stato). Si incrementa a ogni `Open()` riuscito che parte da `st.Open == false` (la ripresa di una cassaforte rimasta aperta non conta).
- `t`: orario Unix dell'ultima transizione (apertura se `open`, chiusura se `closed`), salvato anch'esso.
- `md` / `mr`: eliminazioni bloccate in uscita/in arrivo (`massDel`, `massRecvDel`).

Il client interroga `/api/v1/changes?wait=25` anche a cassaforte chiusa (`run()` avvia `pullLoop` sempre, `client.go:2052-2055`; `pullLoop` aspetta solo se il dispositivo non è collegato, `client.go:1123-1135`), quindi l'hub vede le transizioni entro ~25 s senza richieste in più. `Close()` fa `pushOnce` prima di mettere `st.Open=false` (`client.go:1907`, `1939`): la chiusura arriva con l'interrogazione successiva, al massimo ~25 s dopo. Accettato.

**Quale "aperta" (scelta di Claude):** l'intestazione riporta `st.Open`, cioè "ci sono file in chiaro sul disco", non `cip != nil`. Dopo un riavvio con la cassaforte rimasta aperta (`staleOpen`) l'hub continua a vedere `open`: nessuna falsa "chiusa" mentre i file in chiaro sono ancora sul disco. La ripresa (`Open()` con `recovering`, `client.go:1766`) **non** incrementa `n`, perché è la stessa sessione: niente seconda "aperta".

L'hub salva per ogni `Device`: `VaultOpen bool`, `VaultN int64`, `VaultT int64`, `MassDel`, `MassRecv` (persistiti in `hub-config.json` solo quando cambiano, come già `Version`). Regole nel middleware `withDevice`, con `prev` = valori salvati:

- **Prima volta** (dispositivo senza valori salvati, es. subito dopo l'aggiornamento): salva **senza notificare** (anti-raffica all'aggiornamento).
- `open`, `n > prev.n`: messaggio "aperta alle t"; se `n - prev.n > 1` aggiunge "+k aperture mentre era scollegato" con k = `n - prev.n - 1`.
- `closed`, `n == prev.n`, `prev.open`: "chiusa alle t".
- `closed`, `n > prev.n`: "aperta e chiusa k volte mentre era scollegato", con k = `n - prev.n`.
- `n < prev.n` (stato del client azzerato): salva in silenzio e scrive nel registro dell'hub.
- Intestazione malformata: ignorata (come `validVersion` per la versione); valori assurdi (t nel futuro oltre 1 giorno, n enorme) non notificano.
- `md`/`mr`: notifica quando passano da 0 a >0; niente su aumenti successivi finché non tornano a 0.

## Modifiche ai file (raggruppate)

L'hub conta per dispositivo le scritture e le eliminazioni riuscite, **solo in `apiFile`**: PUT per file e cartelle (le cartelle passano da `putDir`, `hub.go:519-523`), DELETE per le eliminazioni (`hub.go:600-640`). `apiEntry` legge soltanto (`hub.go:468-486`) e non conta. Il primo evento apre una finestra di **2 minuti**; alla scadenza parte un solo messaggio con i conteggi e l'intervallo orario, poi il contatore riparte. File e cartelle si contano insieme come "elementi".

## Tentativi falliti (regola)

Il limitatore è uno solo per IP e condiviso da login, collegamento e cambio password (`hub.go:365`, `744`, `896`); il blocco parte al 5° errore e cresce 1 s, 2 s, 4 s… fino a 15 min (`auth.go:66-72`). Il limitatore **non cambia**. Notifica quando un IP **entra** nel blocco (passa da non bloccato a bloccato), poi al massimo **una volta all'ora per IP**. Il messaggio indica l'endpoint dell'ultimo errore, non un conteggio per tipo.

## IP nei messaggi

`clientIP` usa `RemoteAddr` (`auth.go:81`); nel container di TrueNAS potrebbe essere l'indirizzo del gateway Docker (`hub.go:685-687`). Chi costruisce lo verifica sul NAS: se l'IP è quello del gateway, i messaggi lo omettono. Niente `X-Forwarded-For`.

## Invio

- Un solo goroutine "notifier" con coda in memoria (canale bufferizzato, **massimo 100 messaggi**; se piena, i nuovi si scartano e si scrive nel registro "N notifiche scartate"). Chi genera eventi non aspetta mai.
- Ritenta in caso di errore di rete o 5xx/429 con attesa crescente (5 s → 10 s → … fino a 5 min, rispettando `retry_after` di Telegram per 429); dopo **1 ora** di tentativi un messaggio si scarta. Errori 4xx diversi da 429 (token o chat errati): scarta e mostra l'errore nella pagina.
- Timeout HTTP 15 s. La coda non sopravvive al riavvio dell'hub (accettato).
- **Redazione del token**: ogni errore viene ripulito sostituendo il token con `***` prima di finire nel registro o nella pagina. L'URL base è un campo dell'hub, sovrascrivibile nei test (server Telegram finto con `httptest`).

## Configurazione sul NAS

Nuova sezione **Notifiche Telegram** nella pagina del NAS (`web/hub.html`), nuovi endpoint `withAdmin`:

- Campi: **Token del bot**, **ID della chat**, interruttore **Attive**.
- Il token, una volta salvato, non viene mai restituito: la pagina mostra "configurato (…ultime 4 cifre)" e un campo vuoto per sostituirlo.
- Pulsante **Rileva la chat**: l'utente scrive `/start` al suo bot, l'hub chiama `getUpdates` e propone l'ID della chat più recente. Pulsante **Invia un messaggio di prova**.
- Stato: ultimo invio riuscito, ultimo errore (ripulito), messaggi in coda.
- Istruzioni brevi nella sezione (BotFather → `/newbot` → token; poi `/start` al bot → Rileva la chat).
- Salvataggio in `hubConfig.Telegram { Enabled, BotToken, ChatID }`. `hub-config.json` è già nella cartella dati dell'hub, leggibile solo dall'utente `apps`.

## Documentazione e rilascio

- `LEGGIMI.md` (IT) e la parte EN corrispondente: nuova sezione "Notifiche su Telegram", con cosa vede Telegram (nomi dei dispositivi, IP della rete di casa, orari, conteggi; mai nomi di file).
- `docs/INSTALLA-TRUENAS.md`: nessun cambiamento di rete richiesto.
- Rilascio **0.2.14**. Le notifiche aperta/chiusa funzionano solo dopo l'aggiornamento di **hub e client**; gli altri eventi bastano con l'hub.

## Test

- Server Telegram finto: messaggi ricevuti, testo atteso, token mai presente in registro/risposte, comportamento su 429/5xx/4xx, coda piena.
- Tabella delle transizioni dell'intestazione (prima volta, aperta, chiusa, offline, contatore che scende, malformata).
- Raggruppamento modifiche (molte scritture → un messaggio; due finestre → due messaggi) con orologio controllabile.
- Eventi di sicurezza dell'hub: collegamento, rimozione, login riuscito/fallito, sfoglia, cambio configurazione, disattivazione notificata prima di applicarla.
- Client: contatore persistito e incrementato da `Open()`, intestazione presente.
- Test che avviano il client con `ENCLUCA_NO_TRAY=1`.

## Scelte lasciate a chi costruisce

Nomi di funzioni e file (es. `notify_telegram.go`), forma esatta degli endpoint di configurazione, layout della sezione nella pagina (stile delle sezioni esistenti), testi EN.

## Scelte fatte da Claude (da controllare)

- Finestra di raggruppamento di 2 minuti; coda massima 100; tentativi per 1 ora.
- Prima rilevazione dopo l'aggiornamento senza notifica.
- Inclusi anche: login riuscito alla pagina del NAS, "sfoglia la cassaforte", cambi di configurazione sensibile, avviso di disattivazione inviato prima di applicarla.
- Eliminazioni di massa segnalate tramite la stessa intestazione del client (oggi il blocco è lato client).
- L'intestazione riporta `st.Open` (file in chiaro sul disco); la ripresa dopo un riavvio non conta come nuova apertura.
- Inclusi i ripristini dalla pagina del NAS (cestino, versione, riporta la cassaforte a una data) e tutta la configurazione sensibile elencata.
- Tentativi falliti: una notifica all'ingresso nel blocco, poi al massimo una all'ora per IP; limitatore invariato.
- "Sfoglia": una notifica per sessione di amministrazione.
- Nessun interruttore per singolo evento.
