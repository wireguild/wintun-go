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
