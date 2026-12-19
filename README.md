# screenshot-cam

## Configuration

```jsonc
{
    // `display_index` is used to select a secondary monitor, and defaults to 0.
    // If you exceed the number of active displays, the module will log a subprocess panic on windows.
    "display_index": 0,
    // `persistent_mode` keeps a capture process running so images return quickly. Defaults to false.
    "persistent_mode": true,
    // `max_fps` caps how many screenshots per second persistent mode captures. Defaults to 10.
    // Capture only runs while images are being requested: after 10 seconds with no request it
    // stops, and the next request waits for a fresh screenshot.
    "max_fps": 10
}
```

## Subprocess control

This module needs to interact with the user desktop (i.e. take a screenshot) from a service context. In windows this is tricky because services are in session 0 and the user is in session 1.

We get around this by creating a subprocess

To test subprocess control in a command prompt, I think you need psexec from the pstools suite; I've been testing by:
1. start -> cmd -> right click -> run as administrator
1. in that administrator shell, start a new LocalSystem shell with `..\Downloads\PSTools\PsExec.exe -i -s cmd`
1. in that system shell, my stuff works. without it, one of `WTSQueryUserToken` or `WTSGetActiveConsoleSessionId` fails with 'required privilege is not held by the client' or something
