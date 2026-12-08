Unicode true
!include "MUI2.nsh"
!define APP "IBRA NET"
!define VER "1.0.1"
Name "${APP}"
OutFile "build\IBRA-NET-Setup-${VER}.exe"
InstallDir "$LOCALAPPDATA\Programs\IBRA NET"
RequestExecutionLevel user
SetCompressor /SOLID lzma
!define MUI_ICON "build\icon.ico"
!define MUI_UNICON "build\icon.ico"
!define MUI_FINISHPAGE_RUN "$INSTDIR\IBRA-NET.exe"
!define MUI_FINISHPAGE_RUN_TEXT "تشغيل IBRA NET"
!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_COMPONENTS
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "Arabic"
!insertmacro MUI_LANGUAGE "English"
VIProductVersion "1.0.1.0"
VIAddVersionKey /LANG=${LANG_ENGLISH} "ProductName" "IBRA NET"
VIAddVersionKey /LANG=${LANG_ENGLISH} "CompanyName" "IBRAPROGRAM"
VIAddVersionKey /LANG=${LANG_ENGLISH} "FileDescription" "IBRA NET Setup"
VIAddVersionKey /LANG=${LANG_ENGLISH} "FileVersion" "1.0.1"
VIAddVersionKey /LANG=${LANG_ENGLISH} "LegalCopyright" "Ibrahim Al-Khazraji"

Section "IBRA NET (ضروري)" SecMain
  SectionIn RO
  ExecWait '"$INSTDIR\IBRA-NET.exe" --restore --quiet'
  nsExec::Exec 'taskkill /F /IM IBRA-NET.exe'
  SetOutPath "$INSTDIR"
  File "build\IBRA-NET.exe"
  File "build\icon.ico"
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  CreateDirectory "$SMPROGRAMS\IBRA NET"
  CreateShortcut "$SMPROGRAMS\IBRA NET\IBRA NET.lnk" "$INSTDIR\IBRA-NET.exe" "" "$INSTDIR\icon.ico"
  CreateShortcut "$SMPROGRAMS\IBRA NET\IBRA NET - إرجاع الإنترنت الطبيعي.lnk" "$INSTDIR\IBRA-NET.exe" "--restore" "$INSTDIR\icon.ico"
  CreateShortcut "$SMPROGRAMS\IBRA NET\إلغاء التثبيت.lnk" "$INSTDIR\Uninstall.exe"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\IBRA NET" "DisplayName" "IBRA NET"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\IBRA NET" "DisplayVersion" "${VER}"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\IBRA NET" "Publisher" "Ibrahim Al-Khazraji"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\IBRA NET" "DisplayIcon" "$INSTDIR\icon.ico"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\IBRA NET" "UninstallString" '"$INSTDIR\Uninstall.exe"'
SectionEnd

Section "أيقونة على سطح المكتب" SecDesk
  CreateShortcut "$DESKTOP\IBRA NET.lnk" "$INSTDIR\IBRA-NET.exe" "" "$INSTDIR\icon.ico"
SectionEnd

Section /o "تشغيل مع ويندوز (بالخلفية)" SecStart
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "IBRA NET" '"$INSTDIR\IBRA-NET.exe" --background'
SectionEnd

Section "Uninstall"
  ExecWait '"$INSTDIR\IBRA-NET.exe" --restore --quiet'
  nsExec::Exec 'taskkill /F /IM IBRA-NET.exe'
  ExecWait '"$INSTDIR\IBRA-NET.exe" --restore --quiet'
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "IBRA NET"
  DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\IBRA NET"
  Delete "$DESKTOP\IBRA NET.lnk"
  RMDir /r "$SMPROGRAMS\IBRA NET"
  RMDir /r "$INSTDIR"
SectionEnd
