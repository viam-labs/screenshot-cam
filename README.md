# screenshot-cam

## Configuration

| Parameter | Type | Default | Description |
|---|---|---|---|
| `display_index` | int | `0` | Monitor to capture, for machines with more than one. An index past the number of active displays makes the capture subprocess panic. |
| `persistent_mode` | bool | `false` | Keep a capture process running so images return quickly. When `false`, each image request starts a new process to take one screenshot. |
| `max_fps` | float | `10` | Most screenshots per second to capture. Persistent mode only. Capture runs only while images are being requested: after 10 seconds with no request it stops, and the next request waits for a fresh screenshot. |
| `resize_width` | int | `0` | Width to resize screenshots to. Persistent mode only, and only when `resize_height` is also set. |
| `resize_height` | int | `0` | Height to resize screenshots to. Persistent mode only, and only when `resize_width` is also set. |
| `buffer_size` | int | `4` | Number of frames held in the persistent-mode frame buffer. Values below 4 become 4, and values are rounded up to a power of 2. |

Without `resize_width` and `resize_height`, screenshots wider than 1920 pixels are scaled down to 1920 wide.

Example:

```json
{
  "display_index": 0,
  "persistent_mode": true,
  "max_fps": 10,
  "resize_width": 1280,
  "resize_height": 720
}
```

## Subprocess control

This module needs to interact with the user desktop (i.e. take a screenshot) from a service context. In windows this is tricky because services are in session 0 and the user is in session 1.

We get around this by creating a subprocess

To test subprocess control in a command prompt, I think you need psexec from the pstools suite; I've been testing by:
1. start -> cmd -> right click -> run as administrator
1. in that administrator shell, start a new LocalSystem shell with `..\Downloads\PSTools\PsExec.exe -i -s cmd`
1. in that system shell, my stuff works. without it, one of `WTSQueryUserToken` or `WTSGetActiveConsoleSessionId` fails with 'required privilege is not held by the client' or something
