# WireGuild / wintun-go

Windows-only Go bindings for [Wintun](https://www.wintun.net/), forked from [wintun-go](https://git.zx2c4.com/wintun-go/). The package name is `wintun`.

```go
import "github.com/wireguild/wintun-go"
```

Use Go 1.26.0 or later. At runtime, place the official `wintun.dll` for the process architecture next to your executable. The DLL is distributed separately.

To check the Windows build from another platform, run:

```sh
GOOS=windows GOARCH=amd64 go build ./...
```

The Go bindings are licensed under the [MIT License](LICENSE).

## Session ownership

Call `End` on every successful session and `Close` on each adapter. Copies
share state. Closing an adapter prevents new sessions and waits to free the
native adapter until its sessions finish. Both calls are idempotent and can
return before native cleanup completes.

Return each successfully borrowed packet exactly once to the same session,
using the original slice. Pair `ReceivePacket` with `ReleaseReceivePacket`
and `AllocateSendPacket` with `SendPacket`. Outstanding packets keep the
ring alive after `End`. Stop all waits on the borrowed `ReadWaitEvent`
handle before calling `End`.

## Windows tests

Run `go test -race ./...` for tests without a driver. The integration test
requires an elevated Windows shell and creates a temporary adapter. Place
the matching official DLL beside the test executable and run in PowerShell:

```powershell
go test -c -tags=wintun_integration -o wintun.test.exe .
.\wintun.test.exe '-test.v' '-test.timeout=2m'
```
