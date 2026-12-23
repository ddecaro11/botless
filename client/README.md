# Botless – client desktop

Programma per macOS 14.2+, Windows 10+ e Linux. Registra il microfono e l'audio del computer su due tracce separate, senza far entrare nessun bot nella call.

## Come funziona

- **Dove si elabora.** Sul computer (modelli Whisper o Parakeet, più un modello linguistico facoltativo) oppure sul server. In automatico sceglie in base al computer. Sul computer funziona anche senza account; se c'è un account si sincronizza solo il testo, mai l'audio.
- **Registrazione.** L'audio si salva subito a blocchi cifrati sul disco. Se il programma o la rete si fermano, riprende da dove era.
- **Rilevamento delle call.** Guarda quale app usa il microfono e, per i browser, il titolo della finestra. Propone di registrare e si ferma alla fine della call.
- **Interfaccia.** È la stessa dell'app web (`core/webui`), servita al programma da `internal/desk`.

## Struttura

| Cartella | Contenuto |
| --- | --- |
| `main.go`, `shell.go` | Finestra, icona nella barra, notifiche, scorciatoie (Wails v3) |
| `cmd/botless` | Riga di comando e server MCP locale |
| `cmd/mockbackend`, `cmd/catalog` | Backend finto; firma del catalogo dei modelli |
| `internal/desk` | Funzioni dell'interfaccia: registrazione, calendario, import, dettatura, domande |
| `internal/ondevice` | Modelli, trascrizione e riassunti sul computer |
| `internal/audio`, `internal/detect`, `internal/helper` | Cattura, rilevamento delle call, programmi di sistema |
| `internal/spool`, `internal/uploader`, `internal/archive` | Coda cifrata, invio, archivio locale |
| `internal/policy`, `internal/audit` | Regole aziendali e registro locale |
| `native/` | Codice nativo; in parte da OpenWhispr, licenza MIT (`native/third_party/openwhispr`) |
| `packaging/` | Pacchetti e installer |

## Sviluppo

Servono Go 1.26 e un compilatore C (su Windows MinGW-w64). Su Linux anche `libgtk-4-dev` e `libwebkitgtk-6.0-dev`.

```bash
native/helpers.sh                      # programmi di sistema, in bin/
native/macos/build.sh                  # solo macOS: cattura dell'audio
go test ./...
go run ./cmd/mockbackend               # backend finto su 127.0.0.1:8787
go run .                               # app desktop
go run ./cmd/botless -dir /tmp/prova -synthetic ui    # interfaccia nel browser, audio finto
```

Impostazioni in `config.json`, nella cartella di configurazione dell'utente, sottocartella `Botless`. `BOTLESS_BACKEND_URL` cambia il server.

## Pacchetti

```bash
packaging/build.sh 0.2.0                      # per il sistema in uso, in dist/
PACKAGE=windows packaging/build.sh 0.2.0      # installer Windows da Linux
```

Per la firma: su macOS `SIGN_IDENTITY` e `NOTARY_PROFILE`, su Windows `SIGNTOOL_ARGS`. Prima di distribuire genera una tua chiave per il catalogo dei modelli e firmalo di nuovo con `cmd/catalog`.

Il programma avvisa delle nuove versioni ma non si aggiorna da solo.

I modelli linguistici del catalogo puntano a una revisione precisa su Hugging Face, con impronta SHA-256. Su un computer con 4 core e senza scheda grafica, il riassunto di una riunione di un minuto richiede circa 80 secondi con Ministral 3 3B; con un chip Apple o una scheda grafica dovrebbe volerci molto meno (non ancora misurato). Un modello piccolo può dimenticare qualche dettaglio: i rimandi al minuto servono a controllare.

## Riga di comando e assistenti AI

```bash
botless list
botless show last -transcript
botless ask "Cosa abbiamo deciso sul preventivo?"
botless record -title "Riunione" -in-person -for 30m
```

`botless mcp` è un server MCP in sola lettura. Esempio di configurazione per un assistente:

```json
{ "mcpServers": { "botless": { "command": "botless", "args": ["mcp"] } } }
```

Su macOS il comando è in `Botless.app/Contents/Helpers/botless`, su Windows si chiama `botless-cli.exe`.

## Cosa non è ancora provato

La CI compila, prova e apre il pacchetto su ogni sistema, ma senza scheda audio né call vere. Da provare a mano su un Mac e un PC Windows: cattura dell'audio, permessi, rilevamento delle call, dettatura e avviso nella chat.

Limiti noti:

- Nei browser si legge solo il titolo della scheda attiva; su macOS serve il permesso di Registrazione schermo, altrimenti il servizio non viene riconosciuto.
- Su Windows il microfono si controlla ogni 3 secondi, quindi una call si nota con un piccolo ritardo.
- Su Windows, per importare sul computer file diversi da WAV serve `ffmpeg`.
