# Regole aziendali e distribuzione

Le regole arrivano da due parti: dalla console del team (Impostazioni → Team → Regole), che vale per chi ha un account, e dal sistema di gestione dei dispositivi (MDM), che vale sempre, anche senza account. Se dicono cose diverse vince la più severa.

## Chiavi

| Chiave | Tipo | Effetto | Console | MDM |
| --- | --- | --- | --- | --- |
| `processing` | `local` o `cloud` | Dove si elaborano le riunioni | sì | sì |
| `models` | elenco | Modelli linguistici permessi | sì | sì |
| `require_notice` | sì/no | Bisogna confermare di aver avvisato i partecipanti | sì | sì |
| `block_external` | sì/no | Niente riunioni con persone esterne | sì | sì |
| `retention_days` | numero | Elimina le riunioni dopo questi giorni | sì | sì |
| `minimum_version` | `1.2.3` | Una versione più vecchia non registra | sì | sì |
| `disable_updates` | sì/no | Nessun avviso di nuove versioni: le distribuisce l'azienda | sì | sì |
| `disable_dictation` | sì/no | Niente dettatura | sì | sì |
| `disable_voiceprints` | sì/no | Niente riconoscimento delle voci | sì | sì |
| `notice_text` | testo | Testo dell'avviso | sì | – |
| `internal_domains` | elenco | Altri domini considerati interni | sì | – |
| `max_audio_days` | numero | Per quanto conservare al massimo l'audio | sì | – |
| `public_links` | sì/no | Permette i link pubblici | sì | – |
| `allowed_exports` | elenco | Integrazioni permesse | sì | – |
| `disable_api_keys` | sì/no | Niente chiavi API personali | sì | – |
| `require_sso` | sì/no | Si entra solo con il sistema dell'azienda | sì | – |
| `backend_url` | indirizzo | Server da usare | – | sì |
| `own_domains` | testo, con virgole | Domini interni per `block_external` | – | sì |
| `disable_sync` | sì/no | Le riunioni elaborate sul computer restano lì | – | sì |
| `disable_custom_llm` | sì/no | Niente Ollama e server simili | – | sì |
| `disable_call_detection` | sì/no | Non si accorge delle chiamate | – | sì |
| `disable_import` | sì/no | Niente importazioni | – | sì |
| `disable_markdown_folder` | sì/no | Niente copia delle note su disco | – | sì |

## macOS

Profilo di configurazione per il dominio `eu.botless.desktop`:

```xml
<dict>
  <key>PayloadType</key><string>eu.botless.desktop</string>
  <key>PayloadIdentifier</key><string>com.example.botless</string>
  <key>PayloadUUID</key><string>GENERA-UN-UUID</string>
  <key>PayloadVersion</key><integer>1</integer>
  <key>backend_url</key><string>https://botless.example.com</string>
  <key>processing</key><string>local</string>
  <key>require_notice</key><true/>
  <key>models</key><array><string>claude-opus-5-6</string></array>
</dict>
```

Con un profilo PPPC si può concedere in anticipo «Accessibilità», che serve alla dettatura e all'avviso nella chat. Microfono e audio di sistema li autorizza solo l'utente.

## Windows

Valori in `HKLM\Software\Policies\Botless` (o `HKCU`), con gli stessi nomi: testo `REG_SZ`, sì/no e numeri `REG_DWORD`, elenchi `REG_MULTI_SZ`.

```bat
reg add HKLM\Software\Policies\Botless /v backend_url /t REG_SZ /d https://botless.example.com
reg add HKLM\Software\Policies\Botless /v processing /t REG_SZ /d local
reg add HKLM\Software\Policies\Botless /v require_notice /t REG_DWORD /d 1
```

L'installer non chiede i permessi di amministratore e si installa per l'utente: `Botless-Setup-<versione>.exe /S` è silenzioso.

## Linux

Le stesse chiavi in JSON in `/etc/botless/policy.json`.

## Registro locale

Ogni computer tiene un registro di cosa ha fatto Botless (registrazioni, invii, eliminazioni), senza contenuti: nella cartella dei dati, sottocartella `audit`, una riga JSON per evento. Si vede anche in Impostazioni → Privacy.
