@echo off
chcp 65001 >nul
cd /d "%~dp0"
echo Log in with the server's ALT Xbox account (not your main account).
echo Open the address shown below in a browser and enter the code.
"%~dp0lodestar.exe" login
pause
