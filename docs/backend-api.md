# Contratto client–backend

Questo documento descrive l'API v1: autenticazione, endpoint, formati, errori e tempi. La usano il client desktop, l'app web e chi si integra con Botless. Il client lo implementa in `client/internal/api` e `client/internal/auth`. Il backend finto in `client/internal/mockbackend` lo implementa lato server ed è il riferimento eseguibile: in caso di dubbio, il comportamento del mock è quello atteso.

Versione del contratto: **v1** · Stato: implementato in [`backend/`](../backend/README.md).

## In breve

1. L'utente accede con **OAuth 2.0 Authorization Code + PKCE**, con redirect su loopback (`http://127.0.0.1:<porta>/callback`).
2. All'avvio della registrazione il client crea la riunione con `POST /v1/meetings`.
3. Durante la riunione il client invia l'audio a **blocchi** (15 secondi di norma, 10 dal browser), su **due tracce separate** (`mic` = l'utente, `system` = gli altri partecipanti), con `PUT /v1/meetings/{id}/tracks/{track}/chunks/{seq}`.
4. A fine riunione il client chiama `POST /v1/meetings/{id}/finalize`.
5. Il client interroga `GET /v1/meetings/{id}` ogni 2 secondi finché lo stato è `ready`, poi legge `GET /v1/meetings/{id}/summary` e, se richiesto, `/transcript`.

Ogni chiamata che modifica dati è **idempotente**: il client ripete le richieste dopo errori di rete, crash o sospensione del computer, e il backend deve accettare le ripetizioni senza duplicare nulla.

```
client                                   backend
  │  POST /v1/meetings                      │  crea la riunione (idempotente su client_meeting_id)
  │────────────────────────────────────────▶│
  │  PUT .../tracks/mic/chunks/0            │  a ogni blocco, per ciascuna traccia
  │  PUT .../tracks/system/chunks/0         │  (trascrizione incrementale consigliata)
  │  ...                                    │
  │  POST .../finalize  {last_seq}          │  verifica di avere tutti i blocchi
  │────────────────────────────────────────▶│  → status: processing
  │  GET /v1/meetings/{id}   (ogni 2 s)     │
  │◀────────────────────────────────────────│  → status: ready
  │  GET .../summary                        │
```

## Convenzioni generali

| Aspetto | Regola |
| --- | --- |
| Base URL | Origine del backend, per esempio `https://api.example.eu`. Gli endpoint API sono sotto `/v1`, quelli OAuth sotto `/oauth`. |
| Trasporto | Solo HTTPS (TLS 1.2 o superiore) in produzione. Hosting e dati in UE. |
| Formato | JSON UTF-8 (`Content-Type: application/json`), tranne i blocchi audio (`audio/wav`) e gli endpoint OAuth (form URL-encoded). |
| Nomi dei campi | `snake_case`. |
| Date e ore | RFC 3339 in UTC, per esempio `2026-12-13T09:35:03Z`. Le scadenze delle azioni sono date semplici `YYYY-MM-DD`. |
| Durate e posizioni | Millisecondi interi (`*_ms`), misurati dall'inizio della riunione. |
| ID | Stringhe opache scelte dal backend. Il client non ne deduce nulla. |
| Autenticazione | `Authorization: Bearer <access_token>` su tutti gli endpoint `/v1`. |
| User-Agent | `BotlessDesktop/<versione> (<os>; <arch>)`, per esempio `BotlessDesktop/0.1.0 (darwin; arm64)`. Utile per statistiche e per bloccare versioni difettose. |
| Campi sconosciuti | Il client ignora i campi che non conosce: il backend può aggiungerne senza cambiare versione. Rimuovere o cambiare il significato di un campo richiede `/v2`. |

## Autenticazione

Il client è un'app desktop, quindi un client OAuth **pubblico** (senza secret). Segue la RFC 8252 (OAuth per app native): apre il browser di sistema e riceve il codice su un listener HTTP temporaneo su `127.0.0.1`, su una porta casuale.

### `GET /oauth/authorize`

Pagina web di accesso del backend. Il client la apre nel browser con questi parametri:

| Parametro | Valore |
| --- | --- |
| `response_type` | `code` |
| `client_id` | `botless-desktop` (configurabile) |
| `redirect_uri` | `http://127.0.0.1:<porta>/callback`, con porta variabile a ogni accesso |
| `scope` | `meetings offline_access` |
| `state` | Stringa casuale; il client la verifica al ritorno |
| `code_challenge` | SHA-256 del `code_verifier`, in base64url senza padding |
| `code_challenge_method` | `S256` |

Requisiti per il backend:

- Accettare come `redirect_uri` qualsiasi porta su `127.0.0.1` (e `[::1]`) con percorso `/callback`, come previsto dalla RFC 8252.
- Al termine reindirizzare a `redirect_uri?code=...&state=...`, oppure `redirect_uri?error=...&error_description=...&state=...` in caso di errore o rifiuto.
- Il `code` deve valere al massimo 5 minuti ed essere utilizzabile una sola volta.

### `POST /oauth/token`

Form URL-encoded. Due varianti.

Scambio del codice:

```
grant_type=authorization_code&code=...&redirect_uri=...&client_id=botless-desktop&code_verifier=...
```

Rinnovo:

```
grant_type=refresh_token&refresh_token=...&client_id=botless-desktop
```

Risposta `200`:

```json
{
  "access_token": "at_...",
  "refresh_token": "rt_...",
  "token_type": "Bearer",
  "expires_in": 3600
}
```

Errori secondo la RFC 6749, con status `400`: `{"error": "invalid_grant", "error_description": "..."}`.

Comportamento atteso dal client:

- Rinnova l'access token quando mancano meno di 60 secondi alla scadenza, e una volta in più se una chiamata `/v1` risponde `401`.
- Se il rinnovo risponde `invalid_grant`, considera la sessione chiusa e chiede all'utente di accedere di nuovo. Le riunioni registrate nel frattempo restano sul computer e partono dopo il nuovo accesso.
- Supporta la **rotazione** dei refresh token: se la risposta contiene un nuovo `refresh_token`, il client lo usa al posto del precedente. Se non lo contiene, il client continua a usare quello vecchio.
- Durata consigliata: access token 1 ora, refresh token 90 giorni con rotazione.

### `POST /oauth/revoke`

Form URL-encoded `token=<refresh_token>&client_id=...` (RFC 7009). Chiamato al logout; il client non controlla la risposta.

## Formato audio

| Proprietà | Valore |
| --- | --- |
| Contenitore | WAV canonico (header RIFF di 44 byte) |
| Codifica | PCM lineare con segno, 16 bit, little-endian (`pcm_s16le`) |
| Frequenza | 16.000 Hz |
| Canali | 1 (mono) per blocco |
| Tracce | Due, inviate separatamente: `mic` e `system` |
| Durata di un blocco | `upload.chunk_seconds` (30 s); l'ultimo blocco di ogni segmento può essere più corto |
| Dimensione | Circa 960 KB per un blocco di 30 s; mai oltre `upload.max_chunk_bytes` |

**Le due tracce sono il punto chiave del prodotto.** La traccia `mic` contiene sempre e solo l'utente: non serve diarizzarla e i suoi segmenti vanno attribuiti allo speaker `me`. La diarizzazione serve solo sulla traccia `system`, dove possono esserci più voci. Le due tracce condividono lo stesso orologio: `start_ms` è confrontabile tra le due e permette di ricostruire la conversazione in ordine.

Il client registra l'audio di sistema anche quando gli altri parlano a lungo e l'utente tace, e viceversa: una traccia può contenere lunghi silenzi. Su Windows il loopback non restituisce nulla quando nessuno parla, e il client riempie quei buchi con silenzio, quindi ogni blocco è continuo.

Il PCM non compresso è una scelta dell'MVP: è semplice e senza perdita. Passare a FLAC o Opus è previsto (circa un terzo o un decimo della banda). Si negozierà con il campo `audio.codec` alla creazione, senza cambiare gli endpoint.

## Linea temporale dei blocchi

Queste regole definiscono come il backend ricostruisce la riunione.

- `seq` parte da 0 per ogni traccia e cresce di 1 a ogni blocco, **senza buchi**, anche attraverso le pause.
- `start_ms` è la posizione del primo campione, in millisecondi dall'inizio della riunione (`started_at`).
- All'interno di un segmento di registrazione i blocchi di una traccia sono contigui: `start_ms[n+1] = start_ms[n] + duration_ms[n]`.
- **Pausa:** il client chiude il blocco in corso (che può essere più corto di 30 s) e alla ripresa riparte con un nuovo blocco il cui `start_ms` salta in avanti del tempo passato in pausa. Il backend non deve inventare audio nell'intervallo; la trascrizione semplicemente non ha segmenti lì.
- I blocchi possono arrivare **fuori ordine** (nuovi tentativi dopo un errore) e **ripetuti**. Il backend li ordina per `seq`.
- Le due tracce possono avere un numero di blocchi diverso alla fine.

Esempio: registrazione di 75 s con una pausa da 40 s a 50 s.

| Traccia | seq | start_ms | duration_ms |
| --- | --- | --- | --- |
| mic | 0 | 0 | 30000 |
| mic | 1 | 30000 | 10000 |
| mic | 2 | 50000 | 25000 |

## Endpoint

### `GET /v1/me`

Profilo dell'utente, piano e impostazioni predefinite. Chiamato dopo l'accesso e all'avvio dell'app.

```json
{
  "id": "user_123",
  "email": "giulia@example.com",
  "name": "Giulia Bianchi",
  "plan": "pro",
  "limits": { "monthly_minutes": 0, "used_minutes": 312, "max_meeting_minutes": 240 },
  "settings": { "default_language": "auto", "default_template": "sales" }
}
```

- `plan`: `free`, `pro` o `team`.
- `limits.monthly_minutes`: `0` significa illimitato.
- `settings.default_language`: `auto` o un codice BCP 47 (`it`, `en`, ...). Il client lo usa come `language_hint`.
- `settings.default_template`: il template di riassunto proposto per le nuove riunioni.

### `POST /v1/meetings`

Crea una riunione all'avvio della registrazione. Il client la chiama appena possibile, anche prima del primo blocco; se è offline la chiama quando torna la rete.

Richiesta:

```json
{
  "client_meeting_id": "7dddc807-6c01-4c50-8073-4bf8f4bef8f1",
  "title": "Call con Rossi Srl",
  "started_at": "2026-12-13T09:35:03Z",
  "platform": "zoom",
  "detection": "auto",
  "language_hint": "auto",
  "template": "sales",
  "calendar_event_id": "abc123@google.com",
  "participants": [
    { "name": "Mario Rossi", "email": "mario@rossi.example" }
  ],
  "audio": {
    "codec": "pcm_s16le",
    "container": "wav",
    "sample_rate": 16000,
    "channels": 1,
    "tracks": ["mic", "system"]
  }
}
```

| Campo | Obbligatorio | Note |
| --- | --- | --- |
| `client_meeting_id` | sì | UUID generato dal client: è la **chiave di idempotenza**. |
| `title` | sì | Scelto dall'utente o generato (`Riunione del 13/12/2026 09:35`). Il backend può proporne uno migliore nel riassunto. |
| `started_at` | sì | Istante a cui corrisponde `start_ms = 0`. |
| `platform` | sì | `zoom`, `google_meet`, `teams`, `webex`, `slack`, `in_person`, `other`. |
| `detection` | sì | `auto` se la registrazione è partita da una call rilevata, `manual` altrimenti. Serve alle metriche. |
| `language_hint` | sì | `auto` o BCP 47. Con `auto` il backend rileva la lingua, anche in riunioni miste. |
| `template` | sì | `general`, `sales`, `interview`, `one_on_one`, `standup` o l'ID di un template personalizzato. |
| `calendar_event_id`, `participants` | no | Dal calendario, se collegato. Servono ad abbinare gli speaker ai nomi. |
| `audio` | sì | Formato dei blocchi; vedi Formato audio. |

Risposte:

- `201 Created`: riunione creata.
- `200 OK`: esisteva già una riunione con lo stesso `client_meeting_id` per questo utente; restituisce quella, invariata.

Corpo (in entrambi i casi):

```json
{
  "id": "mtg_dfeebd4ffc5949dbaabb2883",
  "client_meeting_id": "7dddc807-6c01-4c50-8073-4bf8f4bef8f1",
  "title": "Call con Rossi Srl",
  "status": "recording",
  "platform": "zoom",
  "started_at": "2026-12-13T09:35:03Z",
  "duration_ms": 0,
  "upload": { "chunk_seconds": 30, "max_chunk_bytes": 5242880 }
}
```

Errori specifici: `402 quota_exceeded` (minuti del piano esauriti), `422 unsupported_audio_format`, `422 invalid_request`.

### `PUT /v1/meetings/{id}/tracks/{track}/chunks/{seq}`

Carica un blocco audio. `track` è `mic` o `system`; `seq` è un intero da 0.

Header:

| Header | Valore |
| --- | --- |
| `Content-Type` | `audio/wav` |
| `X-Chunk-Start-Ms` | `start_ms` del blocco |
| `X-Chunk-Duration-Ms` | Durata del blocco in ms |
| `X-Content-SHA256` | SHA-256 del corpo, in esadecimale minuscolo |

Corpo: il file WAV.

Risposte:

| Status | Quando | Corpo |
| --- | --- | --- |
| `201 Created` | Blocco nuovo salvato | `{"track": "mic", "seq": 3, "duplicate": false}` |
| `200 OK` | Stesso `seq` già ricevuto con lo stesso hash: ripetizione innocua | `{"track": "mic", "seq": 3, "duplicate": true}` |
| `400 checksum_mismatch` | L'hash non corrisponde al corpo (trasferimento corrotto) | errore con `retryable: true` |
| `409 chunk_conflict` | Stesso `seq` già ricevuto con contenuto **diverso** | errore |
| `409 meeting_not_recording` | La riunione è già stata chiusa e il blocco è nuovo | errore |
| `413 chunk_too_large` | Oltre `max_chunk_bytes` | errore |
| `415 unsupported_audio_format` | Non è un WAV 16 kHz mono 16 bit | errore |

Il client cancella il blocco dal disco **solo dopo** una risposta `200` o `201`. Fino ad allora il blocco resta sul computer, cifrato.

**Consiglio di implementazione:** avviare la trascrizione di ogni blocco appena arriva. A fine riunione resta da trascrivere solo l'ultimo blocco, ed è l'unico modo per rispettare l'obiettivo del PRD di un riassunto entro 30 secondi.

### `POST /v1/meetings/{id}/finalize`

Dichiara la registrazione finita. Il client la chiama solo dopo aver ricevuto conferma per tutti i blocchi.

```json
{
  "ended_at": "2026-12-13T10:20:41Z",
  "duration_ms": 2738000,
  "last_seq": { "mic": 91, "system": 91 },
  "notes": [
    { "offset_ms": 845000, "text": "Rossi chiede uno sconto del 10%" }
  ]
}
```

- `last_seq`: l'ultimo `seq` inviato per ogni traccia; `-1` se una traccia non ha prodotto blocchi.
- `notes`: appunti scritti dall'utente durante la call, con la posizione nella riunione. Vanno integrati nel riassunto (PRD, RF-11).

Il backend verifica di avere tutti i blocchi da 0 a `last_seq` per ogni traccia.

| Status | Quando |
| --- | --- |
| `202 Accepted` | Accettata; corpo = riunione con `status: "processing"` |
| `200 OK` | Già finalizzata in precedenza (ripetizione); corpo = riunione nello stato attuale |
| `409 missing_chunks` | Mancano blocchi. `details.missing` li elenca: `{"missing": {"system": [12, 13]}}` |

Il client considera `missing_chunks` un errore definitivo, perché cancella i blocchi solo dopo la conferma: se mancano, li ha persi il backend. In una versione futura il client potrebbe tenere i blocchi fino al riassunto per poterli reinviare.

### `GET /v1/meetings/{id}`

Stato della riunione. Il client lo interroga ogni 2 secondi dopo `finalize`, rispettando `Retry-After` se presente.

```json
{
  "id": "mtg_dfeebd4ffc5949dbaabb2883",
  "client_meeting_id": "7dddc807-6c01-4c50-8073-4bf8f4bef8f1",
  "title": "Call con Rossi Srl",
  "status": "processing",
  "platform": "zoom",
  "started_at": "2026-12-13T09:35:03Z",
  "ended_at": "2026-12-13T10:20:41Z",
  "duration_ms": 2738000,
  "progress": { "stage": "summarizing", "percent": 80 }
}
```

| `status` | Significato |
| --- | --- |
| `recording` | Creata, in attesa di blocchi e di `finalize` |
| `processing` | Trascrizione e riassunto in corso. `progress.stage`: `waiting_for_chunks`, `transcribing`, `summarizing` |
| `ready` | Riassunto e trascrizione disponibili; compare `language` (lingua rilevata) |
| `failed` | Elaborazione fallita in modo definitivo; `error` spiega perché, con un messaggio mostrabile all'utente |

Quando lo stato è `ready`, il client cancella la copia locale della riunione e mostra una notifica.

### `GET /v1/meetings`

Riunioni dell'utente, dalla più recente. Parametri: `limit` (predefinito 20, massimo 100) e `cursor` (opaco, preso da `next_cursor`).

```json
{
  "items": [ { "id": "mtg_...", "title": "...", "status": "ready", "...": "..." } ],
  "next_cursor": "eyJvZmZzZXQiOjIwfQ"
}
```

### `GET /v1/meetings/{id}/summary`

Disponibile solo con `status: "ready"`; altrimenti `409 not_ready` con `retryable: true`.

```json
{
  "meeting_id": "mtg_dfeebd4ffc5949dbaabb2883",
  "language": "it",
  "template": "sales",
  "title": "Call con Rossi Srl",
  "overview": "Rossi valuta il piano Team per 40 persone; il nodo è il prezzo.",
  "key_points": [
    { "text": "Il team di Rossi usa oggi tre strumenti diversi.", "refs": [{ "start_ms": 120000, "end_ms": 185000 }] }
  ],
  "decisions": [
    { "text": "Si parte con una prova di 30 giorni.", "refs": [{ "start_ms": 2410000, "end_ms": 2450000 }] }
  ],
  "action_items": [
    {
      "text": "Inviare la proposta con lo sconto del 10%",
      "owner": { "name": "Giulia Bianchi", "email": "giulia@example.com" },
      "due_date": "2026-12-18",
      "refs": [{ "start_ms": 845000, "end_ms": 870000 }]
    }
  ],
  "follow_up_email": {
    "subject": "Recap della call di oggi",
    "body": "Ciao Mario,\n\ngrazie per il tempo..."
  },
  "generated_at": "2026-12-13T10:21:05Z"
}
```

Regole:

- Il riassunto è scritto nella lingua della riunione (`language`).
- **Ogni punto, decisione e azione ha almeno un riferimento** (`refs`) al passaggio della trascrizione da cui viene. È la principale difesa contro i contenuti inventati (PRD, Rischi) e permette al client di saltare al punto giusto.
- `owner` e `due_date` sono facoltativi: vanno valorizzati solo se detti esplicitamente nella riunione.
- `follow_up_email` è facoltativa (per esempio assente nel template `standup`).

### `GET /v1/meetings/{id}/transcript`

Disponibile solo con `status: "ready"`.

```json
{
  "meeting_id": "mtg_dfeebd4ffc5949dbaabb2883",
  "language": "it",
  "segments": [
    { "speaker": { "label": "me", "track": "mic" }, "start_ms": 0, "end_ms": 4200, "text": "Buongiorno Mario, mi senti?" },
    {
      "speaker": { "label": "speaker_1", "track": "system", "participant": { "name": "Mario Rossi" } },
      "start_ms": 4300, "end_ms": 6100, "text": "Sì, perfettamente."
    }
  ]
}
```

- `label`: `me` per la traccia `mic`; `speaker_1`, `speaker_2`, ... per le voci della traccia `system`, stabili per tutta la riunione.
- `participant`: presente solo se il backend ha abbinato la voce a un partecipante del calendario.
- Segmenti ordinati per `start_ms`.

### `DELETE /v1/meetings/{id}`

Cancella la riunione con audio, trascrizione e riassunto. Risposta `204 No Content`. Usata quando l'utente annulla una registrazione o elimina una riunione (diritto alla cancellazione, GDPR). Una seconda chiamata risponde `404`.

## Errori

Tutte le risposte di errore `/v1` hanno questa forma:

```json
{
  "error": {
    "code": "missing_chunks",
    "message": "Mancano alcuni blocchi audio.",
    "retryable": false,
    "details": { "missing": { "system": [12, 13] } }
  }
}
```

- `code`: stabile, per il codice del client.
- `message`: in italiano (o nella lingua dell'utente), mostrabile così com'è. Il client lo mostra quando un'operazione fallisce in modo definitivo.
- `retryable`: se `true`, ripetere la stessa richiesta più tardi può funzionare.
- `details`: facoltativo, specifico del codice.

Come reagisce il client:

| Status | Comportamento del client |
| --- | --- |
| `401` | Rinnova il token e ripete una volta; se il rinnovo fallisce, chiede un nuovo accesso e mette in pausa gli invii |
| `429`, `5xx`, errori di rete | Ripete con attesa crescente (da 1 s fino a 60 s, con una componente casuale); rispetta `Retry-After` se più lungo. L'attesa si azzera dopo ogni invio riuscito |
| Altri `4xx` con `retryable: false` | Errore definitivo: la riunione passa a "non riuscita" e il client mostra `message` |
| Qualsiasi errore con `retryable: true` | Come `5xx` |

Codici usati:

| Codice | Status | Significato |
| --- | --- | --- |
| `unauthorized` | 401 | Token mancante, scaduto o revocato |
| `invalid_request` | 400 / 422 | Richiesta malformata o campo non valido |
| `not_found` | 404 | La riunione non esiste o non appartiene all'utente |
| `quota_exceeded` | 402 | Minuti del piano esauriti |
| `unsupported_audio_format` | 415 / 422 | Formato audio non supportato |
| `checksum_mismatch` | 400 | Hash del blocco errato (`retryable: true`) |
| `chunk_conflict` | 409 | `seq` già ricevuto con contenuto diverso |
| `chunk_too_large` | 413 | Blocco oltre `max_chunk_bytes` |
| `meeting_not_recording` | 409 | Blocco nuovo per una riunione già chiusa |
| `missing_chunks` | 409 | `finalize` con blocchi mancanti |
| `not_ready` | 409 | Riassunto o trascrizione non ancora pronti (`retryable: true`) |
| `rate_limited` | 429 | Troppe richieste; con `Retry-After` |
| `unavailable` | 503 | Servizio temporaneamente non disponibile (`retryable: true`) |

## Requisiti non funzionali per il backend

| Requisito | Valore |
| --- | --- |
| Tempo da `finalize` a `ready` | ≤ 30 s al 90° percentile, per riunioni fino a 60 minuti |
| Tempo di risposta di `PUT chunk` | ≤ 500 ms al 95° percentile (esclusa la rete) |
| Disponibilità | ≥ 99,5% |
| Conservazione dell'audio | Cancellato dopo la trascrizione per impostazione predefinita; conservazione opzionale e configurabile dall'admin |
| Residenza dei dati | Audio, trascrizioni, riassunti e modelli in UE |
| Cifratura | TLS 1.2+ in transito, AES-256 a riposo |
| Addestramento | Nessun uso dei dati dei clienti per addestrare modelli |
| Isolamento | Ogni utente vede solo le proprie riunioni (`404`, non `403`, per quelle altrui) |
| Limiti di frequenza | Almeno 10 richieste al secondo per utente sugli upload: un client che recupera una coda arretrata invia blocchi in sequenza, uno alla volta |

## Cosa il client garantisce

- Non perde audio per problemi di rete: i blocchi restano sul disco, cifrati con AES-256-GCM (chiave nel portachiavi del sistema), finché il backend non li conferma.
- Dopo un crash o una chiusura forzata, al riavvio chiude la riunione interrotta con l'audio salvato e la invia.
- Invia i blocchi di una riunione uno alla volta, in ordine di `seq`.
- Chiama `finalize` solo dopo aver ricevuto conferma per tutti i blocchi.
- Non ripete richieste che hanno ricevuto un errore definitivo.

## Oltre la registrazione

Gli endpoint qui sotto completano il prodotto. Le liste rispondono sempre `{"items": [...]}`; le date senza ora sono `AAAA-MM-GG`; le eliminazioni rispondono `204`. Il mock ne implementa solo una parte: per questi il riferimento è `backend/internal/server`, con i suoi test.

### Chi può chiamare

| Credenziale | Come si ottiene | Note |
| --- | --- | --- |
| Token OAuth | `/oauth/authorize` e `/oauth/token` | Ambito `meetings` oppure `read` (sola lettura). Altri client si registrano con `POST /oauth/register` |
| Chiave API `bk_…` | `POST /v1/api_keys` | Nell'header `Authorization: Bearer`. Non può creare altre chiavi |
| Cookie dell'app web | `/login` | Solo dalla stessa origine: le richieste che modificano devono avere l'header `X-Botless` |

### Riunioni

| Endpoint | Cosa fa |
| --- | --- |
| `PATCH /v1/meetings/{id}` | Cambia `title`, `folder_id`, `notes`, `participants` |
| `DELETE /v1/meetings/{id}/tracks/{track}/chunks?from_ms=` | Cancella una traccia da un istante in poi |
| `POST /v1/meetings/{id}/redact` | Dimentica un intervallo `{"from_ms", "to_ms"}` su tutte le tracce, anche nell'audio che deve ancora arrivare |
| `POST /v1/meetings/{id}/retry` | Ripete un'elaborazione non riuscita |
| `PUT /v1/meetings/{id}/summary` | Salva il riassunto modificato a mano |
| `POST /v1/meetings/{id}/summary` | Riscrive il riassunto con un altro `template` |
| `GET /v1/meetings/{id}/transcript?format=` | Trascrizione: senza `format` in JSON, oppure `txt`, `srt`, `vtt` |
| `GET /v1/meetings/{id}/markdown?transcript=1` | Riunione in Markdown |
| `PUT /v1/meetings/{id}/speakers/{label}` | Dice di chi è una voce: `{"name", "email"}` |
| `GET /v1/meetings/{id}/live` | Testo riconosciuto finora: `{"meeting_id", "segments"}` |
| `GET /v1/meetings/{id}/events` | Server-Sent Events: `meeting` (stato), `transcript` (testo dal vivo), `deleted` |
| `POST /v1/meetings/{id}/suggestions` | Durante la call: punto della situazione, domande da fare, questioni aperte |
| `POST /v1/meetings/{id}/actions` | Azione rapida: `action` tra `shorter`, `tldr`, `todo`, `slack`, `email`; `language` facoltativa. Risponde `{"text"}` |
| `GET /v1/meetings/{id}/context` | Riunioni precedenti con le stesse persone |
| `PATCH /v1/meetings/{id}/action_items/{n}` | Segna fatta (`{"done": true}`) la cosa da fare numero `n`, da 0 |
| `GET /v1/tasks?all=1` | Cose da fare di tutte le riunioni; senza `all` solo quelle aperte |
| `PUT /v1/local_meetings/{client_id}` | Salva il testo di una riunione elaborata sul computer: `summary` e `transcript` completi, mai l'audio |

### Ricerca, domande e note

| Endpoint | Cosa fa |
| --- | --- |
| `GET /v1/search?q=&from=&to=&participant=&meeting_id=` | Passaggi di trascrizioni, riassunti e note, con `kind` e `start_ms` |
| `POST /v1/chats`, `POST /v1/chats/{id}` | Domanda all'assistente: `{"text", "meeting_id", "time_zone"}`. Risponde in Server-Sent Events: `text` (pezzi di risposta), poi `done` con il messaggio, oppure `error` |
| `POST /v1/chats/{id}/actions/{action}` | Approva o rifiuta (`{"approve"}`) un'azione proposta. L'assistente non scrive mai da solo |
| `GET /v1/chats`, `GET`, `DELETE /v1/chats/{id}` | Conversazioni |
| `GET`, `POST /v1/notes`; `GET`, `PATCH`, `DELETE /v1/notes/{id}` | Note in Markdown: `title`, `body`, `meeting_id`, `folder_id` |
| `GET`, `POST /v1/folders`; `PATCH`, `DELETE /v1/folders/{id}` | Cartelle: `name`, `parent_id`, `shared` (con il team), `team_can_edit` |
| `GET /v1/people`, `GET /v1/people/{email}` | Persone incontrate e riunioni fatte insieme |

### Personalizzazione

| Endpoint | Cosa fa |
| --- | --- |
| `PATCH /v1/me` | `name` e `settings`: `default_language`, `default_template`, `summary_language`, `keep_audio_days`, `voiceprints` |
| `GET`, `POST /v1/templates`; `PUT`, `DELETE /v1/templates/{id}` | Tipi di riassunto: `name`, `instructions`, `sections: [{"title", "prompt"}]`, `shared` |
| `GET /v1/dictionary`; `PUT`, `DELETE /v1/dictionary/{word}` | Parole da scrivere bene, con `replaces` (forme sbagliate) e `shared` |
| `GET /v1/voiceprints`; `DELETE /v1/voiceprints/{id}` | Voci riconosciute. Esistono solo se l'utente ha attivato `voiceprints`; disattivandolo si cancellano |
| `POST /v1/dictation?language=&clean=1&translate=` | WAV fino a 5 minuti nel corpo; risponde `{"text"}`, ripulito con `clean` e tradotto nella lingua di `translate` |
| `POST /v1/imports?title=` | File audio o video nel corpo, oppure JSON `{"url", "title"}`. Risponde `202` con la riunione |
| `POST /v1/imports/notes?source=` | Note da un CSV (Granola o altri con colonne per titolo e testo). Ripetere aggiorna, non duplica |
| `GET /v1/app` | Ultima versione del programma desktop: `{"version", "url"}`. Senza accesso |

### Condivisione e integrazioni

| Endpoint | Cosa fa |
| --- | --- |
| `GET`, `POST /v1/meetings/{id}/shares`; `DELETE …/shares/{share}` | `kind`: `link`, `domain` o `invite`; `target`, `role` (`viewer` o `editor`), `include_transcript`, `expires_at`, `message`. Risponde con l'`url`; eliminare revoca |
| `GET /v1/calendar/events?from=&to=` | Eventi dei calendari collegati. `409` se non ce n'è nessuno |
| `GET /v1/connections` | Servizi, con `status` (`none`, `ok`, `expired`), `connect_url` per collegarli con OAuth e `manual_fields` per farlo con un token |
| `PUT`, `PATCH`, `DELETE /v1/connections/{provider}` | Collega con un token; cambia `target`, `auto` (esporta ogni riunione), `tasks`; scollega |
| `GET /v1/connections/{provider}/targets` | Dove si può esportare: canali, progetti, pagine |
| `GET`, `POST /v1/meetings/{id}/exports` | Esportazioni fatte; `{"provider", "action_items": [0, 2]}` ne avvia una. Ripetere non crea doppioni |
| `GET`, `POST /v1/api_keys`; `DELETE /v1/api_keys/{id}` | `name`, `scope` (`read` o `meetings`), `expires_in_days`. La chiave si vede solo alla creazione |
| `GET`, `POST /v1/webhooks`; `DELETE /v1/webhooks/{id}` | `url` e `events`: `meeting.ready`, `meeting.failed`, `meeting.deleted` |
| `POST /mcp` | Server MCP (Streamable HTTP) per gli assistenti AI, con OAuth |

**Webhook.** Il corpo è `{"event", "created_at", "meeting"}`. Per verificarlo, calcola HMAC-SHA256 di `<t>.<corpo>` con il segreto e confrontalo con `v1` nell'header `X-Botless-Signature: t=<secondi>,v1=<hex>`; scarta le consegne con `t` troppo vecchio. `X-Botless-Delivery` resta uguale nei nuovi tentativi: serve a riconoscere i doppioni.

### Team

Servono i ruoli `owner` o `admin`, tranne che per leggere il team e i suoi membri.

| Endpoint | Cosa fa |
| --- | --- |
| `POST`, `GET`, `PATCH /v1/workspace` | Crea il team, lo legge, ne cambia `name` e `policy` |
| `GET /v1/workspace/members`; `PATCH`, `DELETE …/members/{id}` | Persone e ruoli |
| `GET`, `POST /v1/workspace/invitations`; `DELETE …/invitations/{email}` | Inviti |
| `PUT`, `DELETE /v1/workspace/domains/{domain}` | Dominio aziendale, da verificare con un record DNS TXT |
| `PUT /v1/workspace/sso` | `type`: `oidc` (`issuer`, `client_id`, `client_secret`) o `saml` (`metadata`) |
| `POST`, `DELETE /v1/workspace/scim_token` | Attiva SCIM 2.0 su `/scim/v2` |
| `PUT /v1/workspace/llm` | Modello nel cloud dell'azienda: `bedrock`, `azure` o `vertex`, senza chiavi |
| `GET /v1/workspace/audit?before=` | Registro delle azioni degli amministratori |

La `policy` è descritta in [`mdm.md`](mdm.md). Altri codici di errore: `policy_violation` (403, una regola aziendale lo vieta), `forbidden` (403), `not_configured` (501, il server non ha quella funzione), `llm_unavailable` (501, nessun modello linguistico configurato), `llm_refused` e `llm_truncated` (422).

## Provare il contratto in locale

```bash
cd client
go run ./cmd/mockbackend          # backend finto su 127.0.0.1:8787
BOTLESS_BACKEND_URL=http://127.0.0.1:8787 go run ./cmd/botless -dir /tmp/prova -synthetic ui
```

Il secondo comando stampa l'indirizzo dell'interfaccia, da aprire nel browser. Con `-fail-every 4` il backend finto fa fallire un blocco su quattro, per provare i nuovi tentativi. Il backend vero si avvia come descritto nel suo [README](../backend/README.md).
