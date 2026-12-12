# Stato dei dispositivi nella pagina del NAS

Approvato il 2026-12-12; lo stesso giorno l'utente ha aggiunto due requisiti: comunicazione
cifrata e intervallo configurabile.

## Scopo

Vedere dalla pagina del NAS, per ogni PC abbinato, se è connesso adesso, quanti file ha e cosa
sta sincronizzando, senza andare sui singoli computer.

## Approcci

1. **Il PC invia un riepilogo al NAS (scelto).** Mostra anche coda di invio, conflitti ed errori,
   che solo il PC conosce. Richiede di aggiornare NAS e PC.
2. Il NAS deduce tutto dalle richieste `/api/v1/changes`. Non richiede di aggiornare i PC, ma non
   vede coda di invio, conflitti ed errori.

## Comportamento

- Ogni PC abbinato invia un riepilogo a intervalli regolari (predefinito 10 secondi), anche durante apertura, chiusura e
  trasferimenti lunghi (usa `Status()`, che risponde anche con `c.mu` occupato).
- L'intervallo si imposta nella pagina del NAS e vale per tutti i PC: 5, 10, 30 secondi, 1 o 5
  minuti. Il NAS lo comunica nella risposta al riepilogo, quindi un cambio arriva a ogni PC al suo
  invio successivo. Nessuna impostazione sui singoli PC.
- Contenuto: file presenti, file da inviare, conflitti, numero di problemi, avanzamento di invio e
  ricezione (file e byte, fatti e totali), eliminazioni di massa in attesa di conferma (inviate e
  ricevute), cassaforte aperta o chiusa, operazione in corso.
- **Connesso**: ultimo contatto negli ultimi 90 secondi. Lo calcola il NAS con il proprio orologio;
  vale qualunque richiesta autenticata, quindi anche quelle dei PC non aggiornati. Non dipende
  dall'intervallo scelto: a riposo i PC contattano comunque il NAS ogni 25 secondi, durante un
  trasferimento contano i dati che passano, durante apertura e chiusura il riepilogo parte almeno
  ogni 30 secondi.
- PC non connesso: resta l'ultimo stato noto, indicato come tale, anche dopo un riavvio del NAS.
- La scheda "Dispositivi" mostra per ogni PC: connessione, versione, "x di y file", stato
  (allineato, invio, ricezione, in attesa di conferma), conflitti, problemi, cassaforte
  aperta/chiusa. Restano gli indicatori "Da aggiornare" e CA e il pulsante "Revoca".
- Testi in italiano e inglese.

## Vincoli

- Comunicazione sempre cifrata: il riepilogo usa le stesse richieste della sincronizzazione
  (`hubRequest`), cioè HTTPS con verifica del certificato abbinato del NAS e token del dispositivo. Mai `http://`, nessun canale nuovo. Il
  NAS legge il riepilogo (deve mostrarlo), chi ascolta la rete no.
- Al NAS arrivano solo numeri e stati: mai nomi di file, percorsi o testi di errore.
- Il NAS non si fida dei dati ricevuti: corpo limitato, numeri negativi rifiutati, operazione in
  corso solo da un elenco noto.
- PC vecchi con NAS nuovo: solo connessione e versione. PC nuovi con NAS vecchio: il 404 del nuovo
  indirizzo non deve produrre errori visibili né cambiare lo stato di connessione.
- `protoVersion` e `minClientVersion` non cambiano.
- Le scritture su disco del NAS non aumentano in modo sensibile: riepilogo in memoria, salvato
  insieme all'ultimo contatto, che il NAS scrive già al massimo una volta al minuto per
  dispositivo. Fa eccezione il cambio aperta/chiusa, salvato subito: è spesso l'ultimo riepilogo
  prima dello spegnimento del PC.

## Fuori ambito

Comandi dal NAS verso i PC, storico o grafici, elenco dei file per PC, notifiche.

## Lasciato a chi implementa

Nomi dei campi, disposizione esatta della tabella, organizzazione del codice.
