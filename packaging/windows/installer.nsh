; Windows 安装程序的额外步骤（由 mygo.json 的 windows.installerInclude 引入）：
; 把命令行版所在的 bin 目录加入当前用户的 PATH，安装后新开的终端里就能
; 直接运行 socket2hook；卸载时只移除本安装程序加的那一条。
;
; 命令行版由 resources/windows-amd64/bin/socket2hook.exe 提供：
; 发版流程先用 `go build -tags cli` 构建它，再运行 mygo build 打包。
; 没有该文件（例如本地只跑 mygo build）时不改 PATH。

!include "WinMessages.nsh"

; 记录本安装程序加入的目录；卸载时据此只删除自己加的那一条。
!define S2H_PATH_KEY "Software\socket2hook\Installer"

; 本文件所在目录。makensis 按主脚本目录解析 File 的相对路径，所以用
; __FILEDIR__ 在 !include 时把这里固定下来，才能把 path.ps1 打进包里。
!define S2H_INCLUDE_DIR "${__FILEDIR__}"

; Windows 版 makensis 的 File 只把反斜杠当路径分隔符（get_dir_name 用
; PLATFORM_PATH_SEPARATOR_STR），Linux/macOS 版只认斜杠：按编译器平台取。
!ifdef NSIS_WIN32_MAKENSIS
!define S2H_PATH_SEP "\"
!else
!define S2H_PATH_SEP "/"
!endif

!macro customInstall
  IfFileExists "$INSTDIR\bin\socket2hook.exe" 0 s2h_no_cli
  !insertmacro S2H_EXTRACT_PATH_SCRIPT
  Call AddToUserPath
  s2h_no_cli:
!macroend

!macro customUnInstall
  ClearErrors
  ReadRegStr $R0 HKCU "${S2H_PATH_KEY}" "PathAdded"
  IfErrors s2h_no_path
  StrCmp $R0 "" s2h_no_path
  !insertmacro S2H_EXTRACT_PATH_SCRIPT
  Call un.RemoveFromUserPath
  s2h_no_path:
!macroend

; 把 path.ps1 解到临时目录。只能在 Section 里展开（File 不能用于函数）。
; 不要把 $OUTDIR 设回 $INSTDIR：SetOutPath 会改变当前目录，卸载程序随后
; RMDir /r "$INSTDIR" 时当前目录若在里面会导致删不掉。
!macro S2H_EXTRACT_PATH_SCRIPT
  InitPluginsDir
  SetOutPath "$PLUGINSDIR"
  File "/oname=socket2hook-path.ps1" "${S2H_INCLUDE_DIR}${S2H_PATH_SEP}path.ps1"
!macroend

; 运行 path.ps1（action 为 add 或 remove），然后通知 Explorer 环境已变化。
; 展开在函数里，标签是函数局部的。
!macro S2H_RUN_PATH_SCRIPT action
  System::Call 'Kernel32::SetEnvironmentVariable(t "MYGO_PATH_DIR", t "$INSTDIR\bin")'
  System::Call 'Kernel32::SetEnvironmentVariable(t "MYGO_PATH_ACTION", t "${action}")'
  ; 32 位安装程序在 64 位 Windows 上走 Sysnative，32 位 Windows 用 SysDir。
  StrCpy $1 "$WINDIR\Sysnative\WindowsPowerShell\v1.0\powershell.exe"
  IfFileExists "$1" s2h_path_run
  StrCpy $1 "$SYSDIR\WindowsPowerShell\v1.0\powershell.exe"
  IfFileExists "$1" s2h_path_run
  Goto s2h_path_done
  s2h_path_run:
  nsExec::Exec '"$1" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$PLUGINSDIR\socket2hook-path.ps1"'
  Pop $0
  SendMessage ${HWND_BROADCAST} ${WM_SETTINGCHANGE} 0 "STR:Environment" /TIMEOUT=5000
  s2h_path_done:
!macroend

Function AddToUserPath
  Push $0
  Push $1
  !insertmacro S2H_RUN_PATH_SCRIPT add
  Pop $1
  Pop $0
FunctionEnd

Function un.RemoveFromUserPath
  Push $0
  Push $1
  !insertmacro S2H_RUN_PATH_SCRIPT remove
  Pop $1
  Pop $0
FunctionEnd
