@echo off
chcp 65001 >nul
cd /d "%~dp0"
rem Settings. Put your own in local.bat (not committed), e.g.
rem   set WORLD_NAME=My AI survival world
rem   set CHAT_LANG=ko
rem   set CAN_PLAY=FriendA,FriendB
set BOT=Gemini
set WORLD_NAME=
set CHAT_LANG=en
set CAN_PLAY=
set LOCAL_ONLY=0
if exist "%~dp0local.bat" call "%~dp0local.bat"
if not "%~1"=="" set BOT=%~1

if not exist "%~dp0lodestar.exe" (
  echo lodestar.exe is missing. Run build.bat first.
  pause
  exit /b 1
)
set ARGS=-lang %CHAT_LANG%
if not "%BOT%"=="" set ARGS=-bots "%BOT%" %ARGS%
if not "%WORLD_NAME%"=="" set ARGS=%ARGS% -name "%WORLD_NAME%"
if not "%CAN_PLAY%"=="" set ARGS=%ARGS% -can-play "%CAN_PLAY%"
if "%LOCAL_ONLY%"=="1" (
  echo [note] LOCAL_ONLY=1: Xbox friends broadcast disabled. LAN / local join only.
  "%~dp0lodestar.exe" serve %ARGS%
) else if exist data\gateway\token_cache.json (
  echo Publishing the world to the Xbox friends tab. Stop with Ctrl+C here or stop.bat
  "%~dp0lodestar.exe" serve -xbox %ARGS%
) else (
  echo [note] No Xbox login yet: LAN only. Run login.bat to publish to the friends tab.
  "%~dp0lodestar.exe" serve %ARGS%
)
pause
