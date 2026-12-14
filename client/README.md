# Botless – client desktop

App desktop (macOS e Windows) che registra le riunioni dall'audio del computer, senza bot nella call, e mostra il riassunto prodotto dal backend. Scritta in Go con [Wails v3](https://v3.wails.io) (v3.1.0).

Il contratto con il backend è in [`../docs/backend-api.md`](../docs/backend-api.md).

## Come funziona

1. **Cattura** su due tracce separate: microfono (l'utente) e audio di sistema (gli altri partecipanti), entrambe a 16 kHz mono.
2. **Chunker:** taglia ogni traccia in blocchi WAV da 30 secondi, riempie di silenzio i buchi e gestisce le pause.
3. **Spool:** salva ogni blocco su disco, cifrato con AES-256-GCM (chiave nel portachiavi del sistema), finché il backend non lo conferma.
4. **Uploader:** in background crea la riunione sul backend, invia i blocchi in ordine *durante* la call, chiude la riunione e attende il riassunto. Ripete dopo errori di rete con attesa crescente; dopo un crash riprende da dove era.
5. **Interfaccia:** finestra e icona nella barra dei menu, rilevamento automatico delle call, notifiche, riassunto e trascrizione.

## Struttura

```
main.go, service.go      app Wails: finestra, icona nella barra, servizio chiamato dal frontend
frontend/dist/           interfaccia (HTML, CSS, JS senza passaggio di build)
internal/audio/          modello audio, cattura (miniaudio, Core Audio tap), sorgente sintetica
internal/chunker/        blocchi da 30 s, WAV, linea temporale e pause
internal/spool/          coda su disco cifrata
internal/uploader/       invio in background, nuovi tentativi, polling dello stato
internal/api/            client HTTP del contratto
internal/auth/           OAuth 2.0 + PKCE con redirect su loopback
internal/recorder/       sessione di registrazione
internal/detect/         rilevamento delle call
internal/keystore/       portachiavi del sistema (Keychain, Credential Manager, Secret Service)
internal/config/         impostazioni
internal/app/            collega tutti i pezzi; usato da app e CLI
internal/mockbackend/    backend finto che implementa il contratto
native/macos/            cattura dell'audio di sistema in Swift (Core Audio process tap)
cmd/botless-cli/         CLI per provare il flusso senza interfaccia
cmd/mockbackend/         avvia il backend finto
```

## Requisiti

- Go 1.26 o successivo (richiesto da Wails v3.1).
- **macOS:** macOS 14.2+ (per il process tap) e Xcode 15.1+.
- **Windows:** un compilatore C per cgo (per esempio MinGW-w64 o llvm-mingw) e WebView2 (già presente su Windows 10/11).
- **Linux** (solo sviluppo): `libgtk-4-dev`, `libwebkitgtk-6.0-dev`, `libsoup-3.0-dev`. Su Linux viene catturato solo il microfono.

## Sviluppo

```bash
# Test (unitari e di integrazione con il backend finto)
go test ./internal/...

# Backend finto su 127.0.0.1:8787
go run ./cmd/mockbackend

# Flusso completo da riga di comando con audio sintetico, 20 volte più veloce
go run ./cmd/botless-cli -synthetic -speed 20 -duration 2m

# App desktop collegata al backend finto, con audio sintetico
BOTLESS_SYNTHETIC_AUDIO=1 go run .
```

L'URL del backend si imposta in `config.json` (nella cartella di configurazione dell'utente, sottocartella `Botless`) o con la variabile `BOTLESS_BACKEND_URL`.

## Build

**macOS**

```bash
./native/macos/build.sh          # compila libbotlessaudio.a (arm64 + x86_64)
go build -o Botless .
```

Per distribuire l'app serve un bundle `.app` firmato e notarizzato, con queste chiavi in `Info.plist`:

- `NSMicrophoneUsageDescription`: per il microfono.
- `NSAudioCaptureUsageDescription`: per l'audio di sistema (process tap).

Il packaging si può fare con la CLI di Wails (`wails3 package`) partendo da un progetto generato con `wails3 init`: va aggiunto un `build/` con icone e `Info.plist`.

**Windows**

```bash
go build -ldflags "-H windowsgui" -o Botless.exe .
```

## Stato

Verificato in questo ambiente (Linux, senza scheda audio):

- Tutti i pacchetti condivisi compilano e passano i test, anche con il race detector: chunker, spool cifrato, rilevamento delle call, flusso completo contro il backend finto con errori simulati, ripresa dopo un crash.
- L'app Wails compila su Linux e funziona in un display virtuale: accesso OAuth, registrazione con audio sintetico, pausa, note, invio, riassunto, trascrizione.
- Rilevamento delle call su Linux, dal vivo con PulseAudio: un processo `chrome` che usa il microfono fa comparire «Call rilevata in Google Chrome»; la registrazione avviata dal banner si ferma da sola 15 s dopo che il browser rilascia il microfono, e la riunione arriva a «Pronto». La cattura di Botless stessa viene ignorata.
- L'app compila anche per Windows (cross-compilazione con MinGW-w64), ma non è stata eseguita.

**Non ancora verificato** (serve un Mac e un PC Windows):

- Cattura dell'audio di sistema su macOS (`native/macos/SystemAudioTap.swift` e il collegamento cgo): scritta seguendo le API di Core Audio, mai compilata.
- Cattura su Windows (WASAPI loopback tramite miniaudio).
- Icona nella barra dei menu e notifiche su macOS e Windows.
- Rilevamento delle call su macOS (oggetti processo di Core Audio, macOS 14+, e titoli delle finestre con CGWindowList) e su Windows (registro `CapabilityAccessManager` e titoli con `EnumWindows`): coperto da test unitari con dati finti, mai eseguito su un sistema reale.

## Limiti noti e prossimi passi

- **Rilevamento delle call:** Botless guarda quale app sta usando il microfono. Zoom, Teams, Slack, Webex, FaceTime, Discord, WhatsApp, Skype e GoTo vengono riconosciute dal processo. Per i browser (Chrome, Edge, Safari, Firefox, Arc, Brave, Opera, Vivaldi) la piattaforma (Google Meet, Teams, Zoom, Slack Huddle, Webex) si ricava dal titolo della finestra; un altro sito viene registrato come `other`. Limiti:
  - si vede solo il titolo della scheda attiva: se la call è in una scheda in secondo piano, il banner dice «Call rilevata in Google Chrome» senza piattaforma;
  - su macOS i titoli si leggono solo se l'utente ha già concesso il permesso di Registrazione schermo (Botless non lo chiede mai da solo);
  - un browser che usa il microfono per altro (dettatura, registrazione vocale) viene scambiato per una call; il banner però chiede sempre conferma prima di registrare.
  Un'estensione per i browser darebbe l'URL esatto della scheda e risolverebbe i primi due limiti.
- **Calendario:** titolo e partecipanti non vengono ancora presi dal calendario.
- **Audio non compresso:** circa 1 MB ogni 30 s per traccia. Passare a FLAC o Opus ridurrebbe la banda.
- **Binding del frontend:** il frontend chiama i metodi Go per nome (`Call.ByName`). Con `wails3 generate bindings` si possono generare binding tipizzati.
