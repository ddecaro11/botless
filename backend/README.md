# Botless – server

Un solo programma Go: API v1, app web in `/app/`, elaborazione delle riunioni, integrazioni e amministrazione. Serve Postgres 16; i lavori in coda stanno anch'essi in Postgres.

## Sviluppo

```bash
createdb botless
../deploy/models.sh ~/botless-modelli          # modelli di trascrizione, circa 520 MB
export BOTLESS_DEV=1 BOTLESS_DEV_LOGIN=io@example.com BOTLESS_MODELS_DIR=~/botless-modelli
export DATABASE_URL=postgres://localhost/botless
ant auth login   # or set ANTHROPIC_API_KEY, ant CLI: https://platform.claude.com/docs/en/cli-sdks-libraries/cli/quickstart
LLM_PROVIDER=anthropic go run ./cmd/botless-server
```

L'app web è su <http://127.0.0.1:8787>. In sviluppo le email, compresi i codici di accesso, si leggono nel terminale. `BOTLESS_DEV_LOGIN` fa entrare il client desktop con quell'indirizzo senza chiedere nulla.

```bash
TEST_DATABASE_URL=postgres://localhost/botless go test ./...    # ogni test usa uno schema suo
```

## In rete

```bash
cd deploy
cp .env.example .env     # dominio, chiave, posta, modello
docker compose up -d     # HTTPS automatico con Caddy
```

Il primo avvio scarica i modelli. Tieni una copia di `BOTLESS_MASTER_KEY` e del database: senza la chiave, audio e credenziali non si leggono più. Il server si fida di `X-Forwarded-For`, quindi non esporlo in rete senza un proxy davanti.

La trascrizione usa la CPU. `BOTLESS_WORKERS` dice quante riunioni elaborare insieme.

## Configurazione

| Variabile | Significato |
| --- | --- |
| `BOTLESS_PUBLIC_URL` | Indirizzo pubblico, `https` (obbligatorio fuori dallo sviluppo) |
| `BOTLESS_MASTER_KEY` | 32 byte in base64: `openssl rand -base64 32` |
| `DATABASE_URL` | Postgres |
| `BOTLESS_LISTEN` | Indirizzo su cui ascoltare, `127.0.0.1:8787` |
| `BOTLESS_DATA_DIR` | Audio cifrato, se non si usa S3 (`data`) |
| `S3_BUCKET`, `S3_REGION`, `S3_ENDPOINT` | Audio su S3 o compatibili; le credenziali sono quelle standard di AWS |
| `BOTLESS_WORKERS` | Riunioni elaborate insieme (`2`) |
| `BOTLESS_SELF_HOSTED` | `1` se il server è di una sola azienda: nessun limite di minuti |
| `BOTLESS_CLIENT_VERSION`, `BOTLESS_CLIENT_URL` | Ultima versione del programma e pagina `https` da cui scaricarla: i client più vecchi avvisano |
| `BOTLESS_ALLOW_PRIVATE_NETWORK` | `1` permette webhook e import da indirizzi interni. Solo per prove |
| `SMTP_ADDR`, `SMTP_USER`, `SMTP_PASSWORD`, `SMTP_FROM` | Posta, per i codici di accesso e gli inviti |
| `BOTLESS_MODELS_DIR` | Modelli di trascrizione e delle voci |
| `STT_BASE_URL`, `STT_API_KEY`, `STT_MODEL` | In alternativa, un servizio di trascrizione compatibile con OpenAI |
| `EMBEDDINGS_MODEL`, `EMBEDDINGS_BASE_URL`, `EMBEDDINGS_API_KEY` | Facoltativo: ricerca anche per significato, oltre che per parole |

Per l'import servono `ffmpeg` e, per i link di YouTube e simili, `yt-dlp`: l'immagine Docker li contiene.

### Modello linguistico

| `LLM_PROVIDER` | Altre variabili |
| --- | --- |
| `anthropic` | `ANTHROPIC_API_KEY` o `ant auth login`; `LLM_MODEL` (predefinito `claude-opus-5-6`) |
| `bedrock` | `LLM_MODEL`, `LLM_REGION`, credenziali AWS del server |
| `vertex` | `LLM_MODEL`, `LLM_REGION`, `LLM_PROJECT`, credenziali Google del server |
| `azure` | `LLM_MODEL` (deployment), `LLM_RESOURCE`, `LLM_API_KEY` |
| `openai` | `LLM_BASE_URL`, `LLM_MODEL`, `LLM_API_KEY`: qualsiasi server compatibile, anche in casa |
| vuoto | I riassunti sono frasi scelte dalla trascrizione, e l'assistente non risponde |

Il modello predefinito richiede che l'organizzazione su Claude conservi i dati per 30 giorni; con conservazione zero usa `LLM_MODEL=claude-opus-5-5`. Se il modello rifiuta una richiesta, il server la ripete su un modello di riserva (`fallbacks`).

Un team può usare il modello nel proprio cloud (Impostazioni → Team → Modello): autorizza l'identità di questo server, senza consegnare chiavi.

### Integrazioni

Registra un'applicazione presso ogni servizio che vuoi offrire, con indirizzo di ritorno `<BOTLESS_PUBLIC_URL>/connect/callback`, e imposta `<SERVIZIO>_CLIENT_ID` e `<SERVIZIO>_CLIENT_SECRET`.

| Servizio | Variabili | Senza applicazione |
| --- | --- | --- |
| Google Calendar e Gmail | `GOOGLE_…` | – |
| Outlook | `MICROSOFT_…` | – |
| Salesforce | `SALESFORCE_…` | – |
| HubSpot, Notion, Slack, Linear, Asana, GitHub | `HUBSPOT_…`, `NOTION_…`, `SLACK_…`, `LINEAR_…`, `ASANA_…`, `GITHUB_…` | L'utente incolla un token |
| Jira | `JIRA_…` | L'utente incolla sito, email e token |

`GOOGLE_…` e `MICROSOFT_…` attivano anche «Accedi con Google» e «Accedi con Microsoft»: aggiungi l'indirizzo di ritorno `<BOTLESS_PUBLIC_URL>/login/oidc/callback`. Google chiede una verifica dell'app per i permessi su calendario e bozze.
