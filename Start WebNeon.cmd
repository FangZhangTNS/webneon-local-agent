@echo off
setlocal DisableDelayedExpansion
if not exist "%~dp0bin\wla.exe" goto incomplete
if not exist "%~dp0bin\wla-desktop.exe" goto incomplete
if not exist "%~dp0extension\manifest.json" goto incomplete
"%~dp0bin\wla.exe" open
if not errorlevel 1 exit /b 0
echo WebNeon could not open. Check WebView2 and any running WebNeon instance.
goto failed
:incomplete
echo Extract the complete Windows ZIP before starting WebNeon.
:failed
pause
exit /b 1
