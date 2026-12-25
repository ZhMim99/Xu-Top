@echo off
chcp 65001 >nul
setlocal EnableExtensions
title Xu-One 一键安装

:: --- self-elevate to Administrator ----------------------------------------
net session >nul 2>&1
if not "%errorlevel%"=="0" (
  echo 正在请求管理员权限，请在弹出的 UAC 窗口点击"是"...
  powershell -NoProfile -ExecutionPolicy Bypass -Command "Start-Process -FilePath '%~f0' -Verb RunAs"
  exit /b
)

:: --- download the PowerShell worker from the repo -------------------------
set "XUONE_PS1_URL=https://raw.githubusercontent.com/ZhMim99/Xu-One/main/scripts/onekey-windows.ps1"
set "XUONE_PS1=%TEMP%\xuone-onekey-windows.ps1"
echo [xu-one] 下载安装脚本 %XUONE_PS1_URL%
powershell -NoProfile -ExecutionPolicy Bypass -Command "try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor 3072; Invoke-WebRequest -UseBasicParsing -Uri '%XUONE_PS1_URL%' -OutFile '%XUONE_PS1%' -ErrorAction Stop } catch { Write-Host ('[xu-one] ERROR: 下载失败: ' + $_.Exception.Message); exit 1 }"
if errorlevel 1 (
  echo.
  echo 下载失败。请检查网络，或手动把 onekey-windows.ps1 放到 %TEMP%\xuone-onekey-windows.ps1 后重试。
  pause
  exit /b 1
)

:: if a bundle.txt sits next to this .bat, use it automatically
if exist "%~dp0bundle.txt" set "XUONE_BUNDLE_FILE=%~dp0bundle.txt"

powershell -NoProfile -ExecutionPolicy Bypass -File "%XUONE_PS1%" %*
set "RC=%ERRORLEVEL%"
echo.
if "%RC%"=="0" (
  echo [xu-one] 一键安装完成。
) else (
  echo [xu-one] 安装失败，退出码 %RC%。请查看上面的错误信息。
)
echo.
pause
exit /b %RC%