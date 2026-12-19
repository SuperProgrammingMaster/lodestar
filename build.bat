@echo off
cd /d "%~dp0"
go build -o "%~dp0lodestar.exe" ./cmd/lodestar && echo built lodestar.exe
pause
