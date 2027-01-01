# dux-go

Common Go packages for Dux Shell and Dux Labs apps

Every app had its own copy of the same logger, IPC code and XDG path helpers. We pulled them out into `dux-go` so we only have to fix them in one place.

## Install

With Go 1.27 or newer, run this from your module to try [paths](paths).

```sh
go get github.com/duxlabs-dev/dux-go/paths@master
```

## Usage

Here's how to give each instance of an app its own socket path.

```go
package main

import (
	"fmt"

	"github.com/duxlabs-dev/dux-go/paths"
)

func main() {
	fmt.Println(paths.New("notes").SocketPath())
}
```

Save that as `main.go` and run `go run main.go`. With `XDG_RUNTIME_DIR=/run/user/1000` and PID 1234, you'll get `/run/user/1000/notes-1234.sock`.

`SocketPath` just gives you the name. Use [ipc](ipc) to listen on the socket and handle requests.

## Packages

| Package | What we use it for |
| --- | --- |
| [paths](paths) | Finding config, data, cache and socket paths |
| [ipc](ipc) | Talking to a running app over a Unix socket |
| [shellapp](shellapp) | Starting and supervising the UI |
| [qtruntime](qtruntime) | Loading dux-qt-runtime from Go |
| [atomicfile](atomicfile) | Saving a file and keeping its permissions |
| [log](log) | Logging to the terminal or a file |
| [weather](weather) | Getting forecasts from Open-Meteo and MET Norway |
| [lyrics](lyrics) | Reading local lyrics and looking up synced lyrics |
| [material](material) | Generating color palettes |

[dux-app-starter](https://github.com/duxlabs-dev/dux-app-starter) shows how the pieces fit together. Click a button in QML or run `myapp ipc counter.add amount=1` from a terminal. Both go through the same Go handler.

## Contributing

[Open an issue](https://github.com/duxlabs-dev/dux-go/issues) if you have a question. PRs are welcome. If you're changing a shared API, show how one of the apps will use it. See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[MIT](LICENSE) · Copyright © 2026–2027 Dux Labs. The [Material color utilities](material/NOTICE) are Apache-2.0.
