@echo off
setlocal DisableDelayedExpansion
if "%~1"=="" goto usage
if "%~2"=="" goto usage
if not "%~3"=="" goto usage
if exist "%~f2" (
    echo Output already exists: "%~f2" 1>&2
    goto error
)

findstr /b /l /c:"#EXT-X-PLAYLIST-TYPE:EVENT" /c:"#EXT-X-PLAYLIST-TYPE:VOD" "%~f1" >nul || goto incomplete
findstr /b /l /c:"#EXT-X-ENDLIST" "%~f1" >nul || goto incomplete
rem Read UTF-8 playlist entries. FFmpeg may skip a missing segment and still report success.
for /f "tokens=2 delims=:" %%C in ('chcp') do set "previous_code_page=%%C"
chcp 65001 >nul || exit /b 1
for /f "usebackq eol=# delims=" %%S in ("%~f1") do (
    if not exist "%~dp1%%S" (
        echo Missing segment: "%~dp1%%S" 1>&2
        goto segment_error
    )
    for %%F in ("%~dp1%%S") do if %%~zF equ 0 (
        echo Empty segment: "%~dp1%%S" 1>&2
        goto segment_error
    )
)
chcp %previous_code_page% >nul

rem Publish the output only after FFmpeg finishes successfully.
set "temp_dir=%~dp2.hls-to-mp4.%RANDOM%"
mkdir "%temp_dir%" || exit /b 1
ffmpeg -nostdin -hide_banner -loglevel error -n -i "%~f1" -c copy "%temp_dir%\recording.mp4"
if not "%errorlevel%"=="0" goto failed
move /-y "%temp_dir%\recording.mp4" "%~f2" <nul >nul || goto failed
if exist "%temp_dir%\recording.mp4" goto failed
rmdir "%temp_dir%"
exit /b 0

:failed
if exist "%temp_dir%\recording.mp4" del "%temp_dir%\recording.mp4"
rmdir "%temp_dir%"
exit /b 1

:segment_error
chcp %previous_code_page% >nul
exit /b 1

:incomplete
echo Use the completed recording playlist (playlist_name). 1>&2
:error
exit /b 1

:usage
echo Usage: %~nx0 ^<recording.m3u8^> ^<output.mp4^> 1>&2
exit /b 2
