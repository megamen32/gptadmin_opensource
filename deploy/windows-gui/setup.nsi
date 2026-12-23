; -*- coding: utf-8 -*-
Unicode true
!include MUI2.nsh
!include nsDialogs.nsh
!include LogicLib.nsh
!include FileFunc.nsh
!include x64.nsh

!ifndef PRODUCT_VERSION
!define PRODUCT_VERSION "1.0.0.0"
!endif
!ifndef OUTPUT_FILE
!error "OUTPUT_FILE is required; use tools/build-windows-installer.py"
!endif
!ifndef INSTALL_SCRIPT
!error "INSTALL_SCRIPT is required; use tools/build-windows-installer.py"
!endif
!ifndef BRIDGE_SCRIPT
!error "BRIDGE_SCRIPT is required; use tools/build-windows-installer.py"
!endif
!ifndef LICENSE_FILE
!error "LICENSE_FILE is required; use tools/build-windows-installer.py"
!endif

Name "Bez Hands"
OutFile "${OUTPUT_FILE}"
InstallDir ""
RequestExecutionLevel admin
ManifestDPIAware true
SetCompressor /SOLID lzma
ShowInstDetails show
ShowUninstDetails show
VIProductVersion "${PRODUCT_VERSION}"
VIAddVersionKey /LANG=1049 "ProductName" "Bez Hands"
VIAddVersionKey /LANG=1049 "FileDescription" "Мастер установки Bez Hands"
VIAddVersionKey /LANG=1049 "FileVersion" "${PRODUCT_VERSION}"
VIAddVersionKey /LANG=1049 "ProductVersion" "${PRODUCT_VERSION}"
VIAddVersionKey /LANG=1049 "LegalCopyright" "Bez Hands contributors; AGPL-3.0"

Var Dialog
Var NodeChoice
Var ExecutorChoice
Var HubInput
Var HubLabel
Var HelpLabel
Var Role
Var HubUrl
Var ExistingRole
Var Maintenance
Var ReinstallChoice
Var Scope
Var Fingerprint
Var InstallId
Var RequestFile
Var ResultFile
Var PowerShell
Var ResultCode
Var Message
Var Parameters
Var HubPort
Var ShellPort
Var DeviceName
Var AdminUrl
Var RegistryKey
Var NextButton
Var SystemDir
Var MenuFolder
Var AutomationResult
Var TrayChoice
Var TrayAction
Var BrowserChoice
Var DesktopChoice
Var SecretsChoice
Var BrowserPref
Var DesktopPref
Var SecretsPref

!define MUI_ABORTWARNING
!define MUI_WELCOMEPAGE_TITLE "Установка Bez Hands"
!define MUI_WELCOMEPAGE_TEXT "Bez Hands помогает управлять компьютерами с помощью ИИ.$\r$\n$\r$\nВыберите, как вы хотите использовать программу. Установщик загрузит нужную сборку и настроит запуск вместе с Windows.$\r$\n$\r$\nПотребуется подключение к интернету."
!insertmacro MUI_PAGE_WELCOME
Page custom ChooseRole LeaveRole
Page custom ChooseMaintenance LeaveMaintenance
Page custom ChooseProviders LeaveProviders
!insertmacro MUI_PAGE_INSTFILES
Page custom FinishPage
!define MUI_UNCONFIRMPAGE_TEXT_TOP "Удалить Bez Hands и отключить его автозапуск?$\r$\n$\r$\nНастройки подключения, данные и учётные данные останутся на компьютере. Повторная установка сможет их использовать."
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "Russian"

!macro MakeRequest
  FileOpen $0 "$RequestFile" w
  FileWriteUTF16LE /BOM $0 "[setup]$\r$\n"
  FileClose $0
  WriteINIStr "$RequestFile" setup install_dir "$INSTDIR"
  WriteINIStr "$RequestFile" setup role "$Role"
  WriteINIStr "$RequestFile" setup maintenance "$Maintenance"
  WriteINIStr "$RequestFile" setup hub_url "$HubUrl"
  WriteINIStr "$RequestFile" setup fingerprint "$Fingerprint"
  WriteINIStr "$RequestFile" setup hub_port "$HubPort"
  WriteINIStr "$RequestFile" setup shell_port "$ShellPort"
  WriteINIStr "$RequestFile" setup name "$DeviceName"
  WriteINIStr "$RequestFile" setup browser_use "$BrowserPref"
  WriteINIStr "$RequestFile" setup computer_use "$DesktopPref"
  WriteINIStr "$RequestFile" setup secrets "$SecretsPref"
  FlushINI "$RequestFile"
!macroend

Function .onInit
  SetShellVarContext all
  ReadEnvStr $0 "ProgramData"
  StrCpy $SystemDir "$0\gptadmin"
  ${If} $INSTDIR == ""
    StrCpy $INSTDIR $SystemDir
  ${EndIf}
  ${If} ${RunningX64}
    SetRegView 64
  ${EndIf}
  InitPluginsDir
  SetOutPath "$PLUGINSDIR"
  File "${INSTALL_SCRIPT}"
  File "${BRIDGE_SCRIPT}"
  File "${MAINTENANCE_SCRIPT}"
  StrCpy $RequestFile "$PLUGINSDIR\request.ini"
  StrCpy $ResultFile "$PLUGINSDIR\result.ini"
  StrCpy $PowerShell "$SYSDIR\WindowsPowerShell\v1.0\powershell.exe"
  ${If} ${RunningX64}
    StrCpy $PowerShell "$WINDIR\Sysnative\WindowsPowerShell\v1.0\powershell.exe"
  ${EndIf}
  IfFileExists "$PowerShell" +4 0
    MessageBox MB_OK|MB_ICONSTOP "Для установки необходим Windows PowerShell 5.1."
    SetErrorLevel 2
    Quit
  ; Preserve an existing per-user installation rather than silently making a
  ; second system installation. An explicit /D path always remains authoritative.
  ${If} $INSTDIR == "$SystemDir"
    IfFileExists "$INSTDIR\node.env" inspect 0
    IfFileExists "$INSTDIR\hub.env" inspect 0
    IfFileExists "$INSTDIR\shellmcp.env" inspect 0
    SetShellVarContext current
    IfFileExists "$LOCALAPPDATA\gptadmin\node.env" user_install 0
    IfFileExists "$LOCALAPPDATA\gptadmin\hub.env" user_install 0
    IfFileExists "$LOCALAPPDATA\gptadmin\shellmcp.env" user_install 0
    SetShellVarContext all
    Goto inspect
    user_install:
      StrCpy $INSTDIR "$LOCALAPPDATA\gptadmin"
  ${EndIf}
  inspect:
  !insertmacro MakeRequest
  nsExec::ExecToStack '"$PowerShell" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$PLUGINSDIR\bridge.ps1" -Action inspect -RequestFile "$RequestFile" -ResultFile "$ResultFile"'
  Pop $ResultCode
  Pop $0
  ${If} $ResultCode != 0
    ReadINIStr $Message "$ResultFile" result message
    MessageBox MB_OK|MB_ICONSTOP "Не удалось проверить установленную копию.$\r$\n$Message" /SD IDOK
    SetErrorLevel 2
    Quit
  ${EndIf}
  ReadINIStr $ExistingRole "$ResultFile" result role
  ReadINIStr $HubUrl "$ResultFile" result hub_url
  ReadINIStr $Scope "$ResultFile" result scope
  ReadINIStr $Fingerprint "$ResultFile" result fingerprint
  ReadINIStr $InstallId "$ResultFile" result install_id
  StrCpy $Role $ExistingRole
  ${GetParameters} $Parameters
  ${If} $ExistingRole != ""
    StrCpy $Maintenance update
    ClearErrors
    ${GetOptions} $Parameters "/REINSTALL" $0
    ${IfNot} ${Errors}
      StrCpy $Maintenance reinstall
    ${EndIf}
  ${EndIf}
  StrCpy $TrayAction run
  StrCpy $RegistryKey "Software\Microsoft\Windows\CurrentVersion\Uninstall\GPTAdmin-$InstallId"
  ${If} $Scope == user
    SetShellVarContext current
  ${Else}
    SetShellVarContext all
  ${EndIf}
  StrCpy $MenuFolder "Bez Hands"
  ${If} $INSTDIR != $SystemDir
  ${AndIf} $INSTDIR != "$LOCALAPPDATA\gptadmin"
    StrCpy $MenuFolder "Bez Hands ($InstallId)"
  ${EndIf}
  ClearErrors
  ${GetOptions} $Parameters "/NOBROWSERUSE" $0
  ${IfNot} ${Errors}
    StrCpy $BrowserPref 0
  ${EndIf}
  ClearErrors
  ${GetOptions} $Parameters "/NOCOMPUTERUSE" $0
  ${IfNot} ${Errors}
    StrCpy $DesktopPref 0
  ${EndIf}
  ClearErrors
  ${GetOptions} $Parameters "/NOSECRETS" $0
  ${IfNot} ${Errors}
    StrCpy $SecretsPref 0
  ${EndIf}
  ; Advanced automation still requires an explicit role for a fresh install.
  ClearErrors
  ${GetOptions} $Parameters "/ROLE=" $0
  ${IfNot} ${Errors}
    StrCpy $Role $0
  ${EndIf}
  ClearErrors
  ; Separate options on whitespace, so unquoted https:// is not cut at '/'.
  ${GetOptions} " $Parameters" " /HUBURL=" $0
  ${IfNot} ${Errors}
    StrCpy $HubUrl $0
  ${EndIf}
  ClearErrors
  ${GetOptions} $Parameters "/HUBPORT=" $HubPort
  ClearErrors
  ${GetOptions} $Parameters "/PORT=" $ShellPort
  ClearErrors
  ${GetOptions} $Parameters "/NAME=" $DeviceName
  ClearErrors
  ${GetOptions} $Parameters "/RESULTFILE=" $AutomationResult
FunctionEnd

Function ChooseMaintenance
  ${If} $ExistingRole == ""
    Abort
  ${EndIf}
  !insertmacro MUI_HEADER_TEXT "Bez Hands уже установлен" "Настройки, данные и подключение сохранятся."
  nsDialogs::Create 1018
  Pop $Dialog
  ${NSD_CreateRadioButton} 0 0 100% 14u "Обновить"
  Pop $0
  ${NSD_CreateRadioButton} 0 44u 100% 14u "Переустановить"
  Pop $ReinstallChoice
  ${If} $Maintenance == reinstall
    ${NSD_Check} $ReinstallChoice
  ${Else}
    ${NSD_Check} $0
  ${EndIf}
  ${NSD_CreateLabel} 12u 17u 96% 24u "Установить новую версию, если она доступна."
  Pop $0
  ${NSD_CreateLabel} 12u 61u 96% 32u "Заново установить файлы программы и восстановить запуск, даже если версия уже актуальна."
  Pop $0
  nsDialogs::Show
FunctionEnd

Function LeaveMaintenance
  ${NSD_GetState} $ReinstallChoice $0
  StrCpy $Maintenance update
  ${If} $0 == ${BST_CHECKED}
    StrCpy $Maintenance reinstall
  ${EndIf}
FunctionEnd

Function ChooseProviders
  ${If} $ExistingRole != ""
    Abort
  ${EndIf}
  !insertmacro MUI_HEADER_TEXT "Предпочтения на этом компьютере" "Выбор не предоставляет доступа и не меняет разрешения Windows."
  nsDialogs::Create 1018
  Pop $Dialog
  ${NSD_CreateCheckBox} 0 0 100% 14u "Использовать BezBrowser для сайтов"
  Pop $BrowserChoice
  ${NSD_CreateCheckBox} 0 23u 100% 14u "Использовать agent-desktop для приложений"
  Pop $DesktopChoice
  ${NSD_CreateCheckBox} 0 46u 100% 14u "Использовать встроенное хранилище секретов"
  Pop $SecretsChoice
  ${NSD_CreateLabel} 0 72u 100% 54u "Для работы с браузером и рабочим столом нужны настроенные компоненты в сеансе пользователя. Системная установка их не запускает."
  Pop $0
  ${If} $BrowserPref != 0
    ${NSD_Check} $BrowserChoice
  ${EndIf}
  ${If} $DesktopPref != 0
    ${NSD_Check} $DesktopChoice
  ${EndIf}
  ${If} $SecretsPref != 0
    ${NSD_Check} $SecretsChoice
  ${EndIf}
  nsDialogs::Show
FunctionEnd

Function LeaveProviders
  ${NSD_GetState} $BrowserChoice $BrowserPref
  ${NSD_GetState} $DesktopChoice $DesktopPref
  ${NSD_GetState} $SecretsChoice $SecretsPref
FunctionEnd

Function ChooseRole
  !insertmacro MUI_HEADER_TEXT "Как вы хотите использовать Bez Hands?" "Выберите подходящий вариант."
  nsDialogs::Create 1018
  Pop $Dialog
  ${If} $Dialog == error
    Abort
  ${EndIf}
  ${NSD_CreateRadioButton} 0 0 100% 14u "Full (Сервер + Клиент)"
  Pop $NodeChoice
  ${NSD_CreateLabel} 12u 17u 96% 22u "Создать свой центр управления. Вы сможете подключать к нему другие компьютеры и ИИ."
  Pop $0
  ${NSD_CreateRadioButton} 0 45u 100% 14u "Клиент (подключить этот компьютер)"
  Pop $ExecutorChoice
  ${NSD_CreateLabel} 12u 62u 96% 20u "У вас уже есть центр управления или его адрес прислал администратор."
  Pop $0
  ${NSD_CreateLabel} 12u 85u 96% 12u "Адрес центра управления"
  Pop $HubLabel
  ${NSD_CreateText} 12u 100u 96% 14u "$HubUrl"
  Pop $HubInput
  ${NSD_Edit_SetCueBannerText} $HubInput 1 "https://admin.example.com"
  ${NSD_Edit_SetTextLimit} $HubInput 800
  ${NSD_CreateLabel} 0 116u 100% 12u ""
  Pop $HelpLabel
  ${NSD_CreateCheckBox} 0 129u 100% 11u "Показывать значок Bez Hands в области уведомлений"
  Pop $TrayChoice
  SetShellVarContext current
  IfFileExists "$APPDATA\GPTAdmin\status\$InstallId\visible" read_pref 0
  ${If} $ExistingRole == ""
    ${NSD_Check} $TrayChoice
  ${EndIf}
  Goto pref_done
  read_pref:
    FileOpen $0 "$APPDATA\GPTAdmin\status\$InstallId\visible" r
    FileRead $0 $1
    FileClose $0
    ${If} $1 == 1
      ${NSD_Check} $TrayChoice
    ${EndIf}
  pref_done:
  ${If} $Scope != user
    SetShellVarContext all
  ${EndIf}
  GetDlgItem $NextButton $HWNDPARENT 1
  ${If} $Role == node
    ${NSD_Check} $NodeChoice
  ${ElseIf} $Role == executor
    ${NSD_Check} $ExecutorChoice
  ${EndIf}
  ${If} $ExistingRole != ""
    EnableWindow $NodeChoice 0
    EnableWindow $ExecutorChoice 0
    ${NSD_Edit_SetReadOnly} $HubInput 1
    ${NSD_SetText} $HelpLabel "Найдена установленная копия. Её назначение, подключение и данные сохранятся."
  ${EndIf}
  ${NSD_OnClick} $NodeChoice ChoiceChanged
  ${NSD_OnClick} $ExecutorChoice ChoiceChanged
  ${NSD_OnChange} $HubInput ChoiceChanged
  Call RefreshChoice
  nsDialogs::Show
FunctionEnd

Function ChoiceChanged
  Pop $0
  Call RefreshChoice
FunctionEnd

Function RefreshChoice
  ${NSD_GetState} $NodeChoice $0
  ${NSD_GetState} $ExecutorChoice $1
  StrCpy $Role ""
  ${If} $0 == ${BST_CHECKED}
    StrCpy $Role node
    ShowWindow $HubInput ${SW_HIDE}
    ShowWindow $HubLabel ${SW_HIDE}
    EnableWindow $NextButton 1
  ${ElseIf} $1 == ${BST_CHECKED}
    StrCpy $Role executor
    ShowWindow $HubInput ${SW_SHOW}
    ShowWindow $HubLabel ${SW_SHOW}
    ${NSD_GetText} $HubInput $HubUrl
    ${If} $HubUrl == ""
      EnableWindow $NextButton 0
    ${Else}
      EnableWindow $NextButton 1
    ${EndIf}
  ${Else}
    ShowWindow $HubInput ${SW_HIDE}
    ShowWindow $HubLabel ${SW_HIDE}
    EnableWindow $NextButton 0
  ${EndIf}
FunctionEnd

Function LeaveRole
  ${NSD_GetState} $TrayChoice $0
  StrCpy $TrayAction hide
  ${If} $0 == ${BST_CHECKED}
    StrCpy $TrayAction show
  ${EndIf}
  ${NSD_GetText} $HubInput $HubUrl
  !insertmacro MakeRequest
  nsExec::ExecToStack '"$PowerShell" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$PLUGINSDIR\bridge.ps1" -Action validate -RequestFile "$RequestFile" -ResultFile "$ResultFile"'
  Pop $ResultCode
  Pop $0
  ${If} $ResultCode != 0
    ReadINIStr $Message "$ResultFile" result message
    MessageBox MB_OK|MB_ICONEXCLAMATION "$Message"
    Abort
  ${EndIf}
FunctionEnd

; Only the optional UI watches this marker. Never stop the Node or executor.
!macro RetireStatus
  IfFileExists "$INSTDIR\setup\gptadmin-status.exe" 0 retired
  FileOpen $0 "$INSTDIR\setup\status.pause" w
  FileClose $0
  StrCpy $1 60
  retry_status:
    Delete "$INSTDIR\setup\gptadmin-status.exe"
    IfFileExists "$INSTDIR\setup\gptadmin-status.exe" 0 retired
    Sleep 100
    IntOp $1 $1 - 1
    ${If} $1 > 0
      Goto retry_status
    ${EndIf}
    Delete "$INSTDIR\setup\status.pause"
    SetErrorLevel 2
    Abort "Закройте индикатор Bez Hands и повторите попытку."
  retired:
  Delete "$INSTDIR\setup\status.pause"
!macroend

Section "Bez Hands"
  ClearErrors
  ${GetOptions} $Parameters "/OFFLINE" $0
  ${IfNot} ${Errors}
    ClearErrors
    FileOpen $0 "$PLUGINSDIR\offline" w
    IfErrors offline_failed
    FileClose $0
    CopyFiles /SILENT "$EXEDIR\bezhands-windows-x64-full.zip" "$PLUGINSDIR"
    CopyFiles /SILENT "$EXEDIR\bezhands-windows-x64-client.zip" "$PLUGINSDIR"
    IfErrors offline_failed offline_ready
    offline_failed:
      SetErrorLevel 2
      Abort
    offline_ready:
  ${EndIf}
  !insertmacro MakeRequest
  DetailPrint "Загружаем и устанавливаем Bez Hands. Это может занять несколько минут."
  nsExec::ExecToLog '"$PowerShell" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$PLUGINSDIR\bridge.ps1" -Action install -RequestFile "$RequestFile" -ResultFile "$ResultFile"'
  Pop $ResultCode
  ${If} $AutomationResult != ""
    CopyFiles /SILENT "$ResultFile" "$AutomationResult"
  ${EndIf}
  ${If} $ResultCode != 0
    ReadINIStr $Message "$ResultFile" result message
    MessageBox MB_OK|MB_ICONSTOP "$Message$\r$\n$\r$\nИсправьте причину и запустите установщик ещё раз." /SD IDOK
    SetErrorLevel 2
    Abort
  ${EndIf}
  ReadINIStr $AdminUrl "$ResultFile" result admin_url
  ReadINIStr $HubUrl "$ResultFile" result hub_url
  ReadINIStr $Message "$ResultFile" result message
  SetOutPath "$INSTDIR\setup"
  !insertmacro RetireStatus
  ${If} ${IsNativeARM64}
    File /oname=gptadmin-status.exe "${STATUS_DIR}/status-arm64.exe"
  ${Else}
    File /oname=gptadmin-status.exe "${STATUS_DIR}/status-amd64.exe"
  ${EndIf}
  File "${INSTALL_SCRIPT}"
  File "${BRIDGE_SCRIPT}"
  File "${LICENSE_FILE}"
  CopyFiles /SILENT "$ResultFile" "$INSTDIR\setup\installed.ini"
  WriteINIStr "$INSTDIR\setup\installed.ini" result menu_folder "$MenuFolder"
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  WriteRegStr SHCTX "$RegistryKey" "DisplayName" "Bez Hands"
  WriteRegStr SHCTX "$RegistryKey" "DisplayVersion" "${PRODUCT_VERSION}"
  WriteRegStr SHCTX "$RegistryKey" "Publisher" "Bez Hands"
  WriteRegStr SHCTX "$RegistryKey" "InstallLocation" "$INSTDIR"
  WriteRegStr SHCTX "$RegistryKey" "UninstallString" '$\"$INSTDIR\Uninstall.exe$\"'
  WriteRegStr SHCTX "$RegistryKey" "QuietUninstallString" '$\"$INSTDIR\Uninstall.exe$\" /S'
  WriteRegDWORD SHCTX "$RegistryKey" "NoModify" 1
  WriteRegDWORD SHCTX "$RegistryKey" "NoRepair" 1
  CreateDirectory "$SMPROGRAMS\$MenuFolder"
  CreateShortcut "$SMPROGRAMS\$MenuFolder\Показать значок.lnk" "$INSTDIR\setup\gptadmin-status.exe" "show"
  CreateShortcut "$SMPROGRAMS\$MenuFolder\Скрыть значок.lnk" "$INSTDIR\setup\gptadmin-status.exe" "hide"
  Delete "$SMSTARTUP\GPTAdmin Status $InstallId.lnk"
  CreateShortcut "$SMSTARTUP\Bez Hands Status $InstallId.lnk" "$INSTDIR\setup\gptadmin-status.exe" "run"
  ${IfNot} ${Silent}
    Exec '"$INSTDIR\setup\gptadmin-status.exe" $TrayAction'
  ${ElseIf} $ExistingRole != ""
    Exec '"$INSTDIR\setup\gptadmin-status.exe" run'
  ${EndIf}
  WriteINIStr "$SMPROGRAMS\$MenuFolder\Панель управления.url" "InternetShortcut" "URL" "$AdminUrl"
  ${If} $Role == node
    CreateShortcut "$SMPROGRAMS\$MenuFolder\Данные для входа.lnk" "$INSTDIR\ADMIN-CREDENTIALS.txt"
  ${EndIf}
  SetErrorLevel 0
SectionEnd

Function FinishPage
  ${If} $ExistingRole == ""
    !insertmacro MUI_HEADER_TEXT "Bez Hands установлен" "Выберите следующий шаг."
  ${ElseIf} $Maintenance == reinstall
    !insertmacro MUI_HEADER_TEXT "Bez Hands переустановлен" "Выберите следующий шаг."
  ${Else}
    !insertmacro MUI_HEADER_TEXT "Bez Hands обновлён" "Выберите следующий шаг."
  ${EndIf}
  nsDialogs::Create 1018
  Pop $Dialog
  ${NSD_CreateLabel} 0 0 100% 48u "$Message"
  Pop $0
  ${If} $Role == node
    ${NSD_CreateButton} 0 58u 145u 18u "Открыть панель управления"
    Pop $0
    ${NSD_OnClick} $0 OpenAdmin
    ${NSD_CreateButton} 155u 58u 145u 18u "Данные для входа"
    Pop $0
    ${NSD_OnClick} $0 OpenCredentials
  ${Else}
    ${NSD_CreateLabel} 0 58u 100% 22u "Центр управления: $HubUrl"
    Pop $0
    ${NSD_CreateButton} 0 88u 180u 18u "Открыть центр управления"
    Pop $0
    ${NSD_OnClick} $0 OpenAdmin
  ${EndIf}
  GetDlgItem $0 $HWNDPARENT 1
  SendMessage $0 ${WM_SETTEXT} 0 "STR:Готово"
  GetDlgItem $0 $HWNDPARENT 3
  EnableWindow $0 0
  nsDialogs::Show
FunctionEnd

Function OpenAdmin
  Pop $0
  ExecShell "open" "$AdminUrl"
FunctionEnd

Function OpenCredentials
  Pop $0
  ExecShell "open" "$INSTDIR\ADMIN-CREDENTIALS.txt"
FunctionEnd

Function un.onInit
  ${If} ${RunningX64}
    SetRegView 64
  ${EndIf}
  InitPluginsDir
  StrCpy $RequestFile "$PLUGINSDIR\request.ini"
  StrCpy $ResultFile "$PLUGINSDIR\result.ini"
  StrCpy $PowerShell "$SYSDIR\WindowsPowerShell\v1.0\powershell.exe"
  ${If} ${RunningX64}
    StrCpy $PowerShell "$WINDIR\Sysnative\WindowsPowerShell\v1.0\powershell.exe"
  ${EndIf}
  ReadINIStr $Role "$INSTDIR\setup\installed.ini" result role
  ReadINIStr $HubUrl "$INSTDIR\setup\installed.ini" result hub_url
  ReadINIStr $InstallId "$INSTDIR\setup\installed.ini" result install_id
  ReadINIStr $Scope "$INSTDIR\setup\installed.ini" result scope
  ReadINIStr $MenuFolder "$INSTDIR\setup\installed.ini" result menu_folder
  StrCpy $RegistryKey "Software\Microsoft\Windows\CurrentVersion\Uninstall\GPTAdmin-$InstallId"
  ${If} $Scope == user
    SetShellVarContext current
  ${Else}
    SetShellVarContext all
  ${EndIf}
FunctionEnd

Section "Uninstall"
  !insertmacro MakeRequest
  nsExec::ExecToLog '"$PowerShell" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$INSTDIR\setup\bridge.ps1" -Action uninstall -RequestFile "$RequestFile" -ResultFile "$ResultFile"'
  Pop $ResultCode
  ${If} $ResultCode != 0
    ReadINIStr $Message "$ResultFile" result message
    MessageBox MB_OK|MB_ICONSTOP "Удаление не завершено.$\r$\n$Message" /SD IDOK
    SetErrorLevel 2
    Abort
  ${EndIf}
  DeleteRegKey SHCTX "$RegistryKey"
  !insertmacro RetireStatus
  Delete "$SMPROGRAMS\$MenuFolder\Показать значок.lnk"
  Delete "$SMPROGRAMS\$MenuFolder\Скрыть значок.lnk"
  Delete "$SMSTARTUP\Bez Hands Status $InstallId.lnk"
  Delete "$SMPROGRAMS\$MenuFolder\Панель управления.url"
  Delete "$SMPROGRAMS\$MenuFolder\Данные для входа.lnk"
  RMDir "$SMPROGRAMS\$MenuFolder"
  Delete "$INSTDIR\setup\install_win.ps1"
  Delete "$INSTDIR\setup\bridge.ps1"
  Delete "$INSTDIR\setup\LICENSE"
  Delete "$INSTDIR\setup\installed.ini"
  Delete "$INSTDIR\setup\install-result.json"
  RMDir "$INSTDIR\setup"
  Delete "$INSTDIR\Uninstall.exe"
  DetailPrint "Программа удалена. Настройки и данные сохранены в $INSTDIR."
  SetErrorLevel 0
SectionEnd
