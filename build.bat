@echo off
chcp 65001 >nul
echo ============================================
echo   PANDORA // CHAOS CONSOLE  -  build
echo ============================================
cd /d "%~dp0"

go build -trimpath -ldflags "-s -w" -o Pandora.exe .
if errorlevel 1 (
  echo [FAIL] build failed, check Go installation.
  pause
  exit /b 1
)

echo [OK] Pandora.exe generated.
echo.
echo Run:  Pandora.exe
echo Stop: tray menu / Ctrl+Shift+Alt+P / red button
echo.
pause
