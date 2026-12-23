# Botless

Assistente per le riunioni senza bot: registra l'audio dal computer, lo trascrive, lo riassume e risponde alle domande sulle riunioni passate. Tutto sul computer dell'utente, oppure su un server.

| Cartella | Cosa contiene |
| --- | --- |
| [`client/`](client/README.md) | Programma per macOS, Windows e Linux (Go, Wails v3) e comando `botless` |
| [`backend/`](backend/README.md) | Server: API, elaborazione, integrazioni, team, app web |
| `core/` | Parti comuni: trascrizione, riassunti, modelli linguistici, interfaccia |
| [`deploy/`](deploy/) | Docker, Compose e Caddy per mettere il server in rete |
| [`docs/backend-api.md`](docs/backend-api.md) | API v1 |
| [`docs/mdm.md`](docs/mdm.md) | Regole aziendali e distribuzione con MDM |

## Provarlo in cinque minuti

Il client funziona anche da solo, senza server né account:

```bash
cd client
packaging/build.sh 0.2.0      # crea il pacchetto in client/dist
```

Al primo avvio scegli «Su questo computer» e scarica il modello di trascrizione consigliato. Per il server segui [`backend/README.md`](backend/README.md).

I pacchetti dei tre sistemi si trovano anche tra gli artefatti di ogni esecuzione della CI «client». Non sono firmati: macOS e Windows mostrano un avviso all'apertura.

Botless registra persone: avvisa sempre chi partecipa. L'app può scrivere l'avviso nella chat della call, e un'azienda può renderlo obbligatorio.
