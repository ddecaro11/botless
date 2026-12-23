; Per-user installer: no administrator needed.
;   makensis -DVERSION=0.2.0 -DSRC=<folder> -DOUT=<file> installer.nsi
; Silent, for device management: Botless-Setup.exe /S
Unicode true
!include MUI2.nsh
Name "Botless"
OutFile "${OUT}"
InstallDir "$LOCALAPPDATA\Programs\Botless"
RequestExecutionLevel user
SetCompressor /SOLID lzma
VIProductVersion "${VERSION}.0"
VIAddVersionKey ProductName "Botless"
VIAddVersionKey FileDescription "Botless"
VIAddVersionKey FileVersion "${VERSION}"
VIAddVersionKey ProductVersion "${VERSION}"
VIAddVersionKey LegalCopyright "Botless"
!define MUI_ICON "botless.ico"
!define MUI_UNICON "botless.ico"
!define MUI_FINISHPAGE_RUN "$INSTDIR\Botless.exe"
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "Italian"
!insertmacro MUI_LANGUAGE "English"
!define UN "Software\Microsoft\Windows\CurrentVersion\Uninstall\Botless"

Section
  nsExec::Exec 'taskkill /IM Botless.exe /F'
  Sleep 500
  SetOutPath "$INSTDIR"
  File "${SRC}\*.*"
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  CreateShortcut "$SMPROGRAMS\Botless.lnk" "$INSTDIR\Botless.exe"
  WriteRegStr HKCU "${UN}" "DisplayName" "Botless"
  WriteRegStr HKCU "${UN}" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "${UN}" "DisplayIcon" "$INSTDIR\Botless.exe"
  WriteRegStr HKCU "${UN}" "Publisher" "Botless"
  WriteRegStr HKCU "${UN}" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  WriteRegStr HKCU "${UN}" "QuietUninstallString" '"$INSTDIR\Uninstall.exe" /S'
  WriteRegDWORD HKCU "${UN}" "NoModify" 1
  WriteRegDWORD HKCU "${UN}" "NoRepair" 1
  ; Windows 11 has WebView2; on Windows 10 it may be missing.
  ReadRegStr $0 HKLM "SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" "pv"
  ReadRegStr $1 HKCU "Software\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" "pv"
  StrCmp "$0$1" "" 0 +2
    MessageBox MB_OK|MB_ICONINFORMATION "Per usare Botless serve Microsoft Edge WebView2: scaricalo da https://developer.microsoft.com/microsoft-edge/webview2/" /SD IDOK
SectionEnd

Section "Uninstall"
  nsExec::Exec 'taskkill /IM Botless.exe /F'
  Sleep 500
  ; Only what was installed: recordings and notes are elsewhere and stay.
  Delete "$INSTDIR\*.exe"
  Delete "$INSTDIR\*.dll"
  Delete "$INSTDIR\LICENZE.txt"
  RMDir "$INSTDIR"
  Delete "$SMPROGRAMS\Botless.lnk"
  DeleteRegKey HKCU "${UN}"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "Botless"
SectionEnd
