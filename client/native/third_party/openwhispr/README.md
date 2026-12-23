Programmi presi senza modifiche da OpenWhispr
(commit 9ce09c3be062344a1e849694ae62d6c4fb3dfb6f, licenza MIT, vedi `LICENSE`):

- `macos-meeting-chat.swift`, `windows-meeting-chat.c`: scrivono un avviso nella chat di Zoom e Teams;
- `macos-fast-paste.swift`, `windows-fast-paste.c`, `linux-fast-paste.c`: incollano il testo dettato nella finestra attiva.

`native/helpers.sh` li compila; il client li avvia come programmi separati (`internal/helper`).
