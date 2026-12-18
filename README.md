# codexx

Run the official Codex terminal UI on the same local app-server as ChatGPT Desktop on macOS. Open a conversation in either client and keep the terminal attached while the other client resumes it.

## Quick start

Install the ChatGPT or Codex desktop app on macOS and put the official `codex` executable on PATH. It must support `--remote unix://PATH`.

Download the [latest release](https://github.com/cxa/codexx/releases/latest) for Apple Silicon (`darwin-arm64`) or Intel (`darwin-amd64`). Compare `shasum -a 256` on the downloaded file with `SHA256SUMS`. Install the matching file as `codexx` in a directory on PATH. For example, on Apple Silicon:

```sh
mkdir -p ~/.local/bin
install -m 755 codexx-darwin-arm64 ~/.local/bin/codexx
codexx bridge version
```

To build from source with Go 1.23 or later, run `go install github.com/cxa/codexx@latest` and add Go's bin directory to PATH.

If Desktop is already open without the bridge, finish any running work and quit it fully with ⌘Q. Run `codexx` from your project. It launches Desktop in the background if needed and attaches the CLI. Keep Desktop running while using shared sessions.

```sh
codexx
codexx -C ~/Projects/example "Explain this repository"
codexx resume --last
codexx resume "$THREAD_ID"
codexx bridge status
```

To start Desktop without a terminal session, run `codexx bridge start`. Opening Desktop normally after quitting it starts an unbridged instance. To return to ordinary operation, quit the bridged app and reopen it normally. No login item, shell alias, app bundle patch or global environment override is installed.

## Integration

Editors can launch `codexx` directly in a PTY with their usual Codex options. Omit any existing `--remote`, `--no-daemon` or independent daemon startup logic. The wrapper supplies the current directory unless you set `-C` or `--cd`. It preserves the terminal, signals and CLI exit status through exec.

`codexx bridge socket` prints the active Unix socket path for local WebSocket clients. It and `bridge status` never start the app. Rediscover the path after every Desktop restart. A missing or ambiguous bridge fails explicitly. Use ordinary `codex` for a standalone session. Management and batch commands such as `codexx login`, `codexx exec`, and `codexx --version` run the official CLI directly.

Set `CODEXX_APP` to an alternate .app path before launch. Default search order is /Applications/ChatGPT.app then /Applications/Codex.app. Use the same absolute `CODEX_HOME` across clients.

## How it works

On launch, macOS passes a process-scoped `CODEX_CLI_PATH` override to Desktop. For its long-lived app-server invocation, codexx runs the same `codex` executable found on the terminal's PATH with the original arguments plus a private Unix listener. It forwards Desktop's newline-delimited JSON over WebSocket and connects the terminal to that listener with `--remote unix://…`. The bridge checks the owner and permissions of the endpoint, including Codex's redirected sockets. Applications running as your user can access the endpoint. The bridge adds no TCP listener.

Desktop retains control of account, tools and remote access. This project does not enable Remote Control or pair devices. Mobile access depends on your existing Desktop connection. Sessions held by a separate daemon must be released there before resuming through Desktop.

This is an unofficial integration. Desktop updates may change its launcher or tool bindings. The native test checks that the server reports the terminal CLI version and accepts a second client. It does not exercise GUI startup, Desktop-specific MCP tools, or a phone. Each new Desktop launch resolves `codex` from PATH, so routine CLI upgrades need no matching codexx release. After updating the CLI, fully quit Desktop and launch it through `codexx` again to pick up the new version.

## Tests

```sh
go test ./...
go vet ./...
CODEXX_TEST_NATIVE=1 go test -count=1 -run TestNative
```

The opt-in test starts the installed CLI's server in a temporary home, creates a thread over the socket, resumes it from the Desktop side and checks cleanup. No GUI, account or model turn is required.

## Credits

Independent Go implementation inspired by [Kota Kobayashi's codex-desktop](https://github.com/k3k8/codex-desktop). MIT license. See [LICENSE](LICENSE) and [third-party notices](THIRD_PARTY_NOTICES). Binary releases include these notices via `codexx bridge licenses`.
