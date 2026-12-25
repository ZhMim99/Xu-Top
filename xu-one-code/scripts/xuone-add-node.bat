@echo off
setlocal EnableExtensions
title Xu-One + Xu 添加节点 (交互式)
cd /d "%~dp0"

echo ======================================================================
echo   Xu-One / Xu  交互式添加服务器节点
echo   前提: 该服务器已跑过 install-server.sh (有 /etc/xu-one/client-bundle)
echo   过程: SSH 拉配置 -^> 建本地任务 -^> 写入 FlClash -^> 烟测
echo ======================================================================
echo.

set "TRIES=0"
:askname
set "NODE="
set /p "NODE=1/4 节点名字 (英文/数字, 例如 sglite): "
if not "%NODE%"=="" goto askip
set /a TRIES+=1
if %TRIES% GEQ 3 goto cancel
goto askname

:askip
set "TRIES=0"
set "IP="
set /p "IP=2/4 服务器 IP 或域名: "
if not "%IP%"=="" goto askport
set /a TRIES+=1
if %TRIES% GEQ 3 goto cancel
goto askip

:askport
set "SPORT="
set /p "SPORT=3/4 SSH 端口 (直接回车 = 22): "
if "%SPORT%"=="" set "SPORT=22"

set "SUSER="
set /p "SUSER=4/4 SSH 用户 (直接回车 = root): "
if "%SUSER%"=="" set "SUSER=root"

echo.
echo   要添加的节点:  %NODE%   ^<==   %SUSER%@%IP%:%SPORT%
echo   稍后会提示输入一次 SSH 密码 (输入时屏幕不显示, 属正常)。
echo.
set "GO="
set /p "GO=按回车开始, 输入 n 取消: "
if /i "%GO%"=="n" exit /b 0

if not exist "%~dp0onekey-windows.bat" (
  echo [错误] 同目录下找不到 onekey-windows.bat
  pause
  exit /b 1
)

call "%~dp0onekey-windows.bat" -Node %NODE% -Ssh %SUSER%@%IP% -SshPort %SPORT%
exit /b %ERRORLEVEL%

:cancel
echo.
echo [取消] 没有输入内容, 退出。
exit /b 1