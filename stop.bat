@echo off
chcp 65001 >nul
cd /d "%~dp0"
rem Saves the world and stops BDS and the gateway
"%~dp0lodestar.exe" stop
pause
