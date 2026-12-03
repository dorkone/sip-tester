# SIP Tester

A native desktop app for testing and debugging outbound SIP calling. Written in Go, no
webview. Runs on Windows, macOS and Linux.

| Column | What it does |
|---|---|
| **Users** | Profiles: a *registered account* (REGISTER + digest auth) or a *direct trunk* (no registration; the far end trusts your IP or tech prefix). Register/unregister, OPTIONS ping, Settings. The ⋮ menu duplicates a user, exports the users you tick to JSON (passwords only if you ask), and imports such a file. |
| **Call** | Number (or full `sip:user@host`) to dial, call / hang up, hold / resume, blind transfer, mute, pop-out dialpad, batch test, and live quality figures. Below it: recent calls, pings and registrations — click one to load its trace. |
| **SIP trace** | Every message on the wire for the selected entry, with timestamp, direction and peer address. Click a row to expand the full message; expand/collapse all; copy; save as `.txt` or `.pcap` (opens in Wireshark). |

The trace also carries notes from the tool itself: DNS lookups, timeouts, where RTP actually
arrived from versus what the SDP said, STUN/ICE/TURN/DTLS progress, quality at the end of the
call, and hints for common 401/403/404 causes.

## Users

**Edit user** has three tabs.

- **Connection** — type (registered account or direct trunk), server, transport, user or
  caller ID, auth user, password, registration expiry.
- **Signalling** — display name, From domain, tech prefix, `P-Asserted-Identity`, outbound
  proxy, 100rel/PRACK, default DTMF method, session timer, extra headers.
- **Media** — which codecs are enabled and in what order (drag a row, or use its arrows), and
  media encryption.

### Direct trunk (no registration)

Calls go out as a bare `INVITE` to the server, the way one switch talks to another. If a
password is set it is used only when the server challenges.

If the far end authenticates by IP and you are behind NAT, turn on STUN or set
**Settings → SIP → Advertised IP** to your public address so Via, Contact and SDP carry it.

The local SIP port defaults to UDP 5060. It is where replies and in-call requests from the far
end (BYE, re-INVITE) arrive. **Inbound calls are not answered** (they are traced and rejected
with `486 Busy Here`).

## Transports and addressing

UDP, TCP, TLS, WebSocket (WS) and secure WebSocket (WSS), per user. The WebSocket URL path is
set next to the transport.

IPv4 and IPv6: a server given as an IPv6 address (`[2001:db8::1]:5060`), or a name that only
resolves to IPv6, is called over IPv6. STUN and TURN are IPv4 only.

When the server is a host name, the trace starts with the SRV and address records found.

## Codecs

PCMU and PCMA (G.711), Opus, and G.729. Each user has its own list; **Settings → Media** holds
the default for new users.

## Media encryption

Per user (**Edit user → Media**):

- **SRTP (SDES), optional or required** — keys in the SDP (`a=crypto`; suites
  `AES_CM_128_HMAC_SHA1_80` and `_32`). Optional offers keys on `RTP/AVP` and accepts a plain
  answer; Required offers `RTP/SAVP`. The keys are only private when the transport is TLS.
- **DTLS-SRTP** — offers `UDP/TLS/RTP/SAVP` with a certificate fingerprint, runs the DTLS
  handshake on the media path (directly, over the ICE-selected pair, or through TURN) and
  checks the peer's certificate against its SDP fingerprint.

With Required or DTLS, a call the far end answers without it is hung up.

## In-call features

- **Hold / Resume** — re-INVITE with `a=sendonly` / `a=sendrecv`. A hold from the far end is
  noted in the trace.
- **Transfer** — blind transfer by `REFER`. Progress (`NOTIFY`) shows in the trace; the call
  ends when the new call is reported answered and stays up if the transfer fails.
- **DTMF** — RFC 4733 RTP events, SIP INFO (`application/dtmf-relay`) or in-band tones. Each
  user has a default; the dialpad can override it for the current call. With no call up, the
  dialpad types into the number box.
- **Session timers** (RFC 4028) — set an interval per user. The tool refreshes with re-INVITEs
  when it is the refresher, and hangs up if the far end is the refresher and stops refreshing.
- **100rel / PRACK** — `Supported: 100rel` is sent by default and a reliable 18x is
  acknowledged with PRACK. Per user it can be turned off or made required.
- **Quality** — loss and jitter measured on received audio; round trip time and the far end's
  view from RTCP when it sends reports; and a MOS estimate from those. The estimate reflects
  the network only (the codec is not considered), so use it to compare calls.

## Audio

**Settings → Audio**

- Choose the microphone and speaker.
- Send a looped **audio file** instead of the microphone. WAV, MP3, FLAC, Ogg Vorbis, AAC and
  M4A are decoded by the app. Other formats work if `ffmpeg` is on the PATH or next to the
  program.
- **Record** every call as a stereo WAV: left channel is what was sent, right what was received.

## Batch test

**Batch test…** in the Call column places N calls, M at a time, each held for a set time,
without the sound card (the audio file is sent if one is set). It reports answered and failed
counts, the outcome breakdown, setup time and audio quality. Every call also appears under
Recent with its full trace.

## NAT traversal

**Settings → NAT traversal** — all off by default.

- **STUN** (defaults `stun.l.google.com:19302`, `stun.cloudflare.com:3478`) — for calls to
  public servers, the discovered public IP and port of the SIP and RTP sockets go into Via,
  Contact and SDP. Two servers are compared; if they disagree the NAT is symmetric and the
  trace says the mapping cannot be trusted. A manual Advertised IP takes precedence.
- **ICE** — offers host, server-reflexive and relay candidates and runs connectivity checks
  before sending audio. If the far end's SDP has no ICE (most trunks), the trace says so and
  plain RTP is used.
- **TURN** — your own server and credentials, reached over UDP, TCP or TLS. The relay address
  becomes one more ICE candidate, used when no direct pair answers. "Force" sends every call
  through the relay, with or without ICE. There are no public TURN servers to default to.

## Where things are stored

Config and history live in the per-user config directory: `%AppData%\siptester` on Windows,
`~/Library/Application Support/siptester` on macOS, `~/.config/siptester` on Linux.
Recordings go to a `recordings` folder there unless you choose another.

**Passwords (SIP and TURN) are stored there in plain text**, and an account export that
includes passwords is plain text too.

File and folder pickers use the operating system's own dialog. On Linux that needs `zenity`
(or the compatible `matedialog` or `qarma`); without it a built-in picker is shown.

## Building

Requires **Go 1.27.4 or newer**, a C compiler, and `make`.

```sh
make                 # native binary into dist/
make windows         # cross-compile dist/SIPTester-windows-amd64.exe (on Linux, needs mingw-w64)
make macos-app       # on a Mac: dist/SIP Tester.app   (GOARCH=amd64 or arm64 to choose)
make test            # the whole test suite            (TESTFLAGS=-short skips the internet test)
make lint            # formatting, unhandled errors, deprecated APIs
make vuln            # known vulnerabilities in dependencies
make run             # build and start
make info            # show which toolchain a build would use
make clean
```

`make VERSION=v1.2.3 …` stamps the build; the version appears in the window title. By default
the current git tag or commit is used.

### What each platform needs

- **Linux (Debian/Ubuntu):**
  `sudo apt install pkg-config libgl1-mesa-dev xorg-dev libwayland-dev libxkbcommon-dev`
  and, for `make windows`, `gcc-mingw-w64-x86-64`.
- **macOS:** the Xcode command line tools.
- **Windows:** build it from Linux with `make windows`. The `.exe` is self-contained.

Some tests use `ffmpeg` and `openssl` when they are installed and skip themselves otherwise.

### Building on Linux without root

The app's GUI is drawn with OpenGL, so compiling it needs the *development files* (C headers
and linker names) of OpenGL, X11, Wayland and xkbcommon. Those normally come from the `apt`
packages above, which need root to install. The libraries themselves are already present on
any desktop Linux; only the development files are missing.

Downloading a package needs no privileges — only installing it does. So the same packages can
be fetched and unpacked into a private folder, and the build pointed there:

```sh
make setup-noroot            # GUI development files only
make setup-noroot-windows    # ...plus the Windows cross-compiler (about 400 MB)
make                         # builds as usual
```

Nothing outside the private folder is touched. By default it is `~/.local/sipdev`; pass
`SIPDEV=/some/path` on every `make` command to use another place.

What `make setup-noroot` creates there:

| Path | Contents |
|---|---|
| `debs/`, `mingw-debs/` | The downloaded `.deb` files. Safe to delete afterwards. |
| `sysroot/` | The `-dev` packages unpacked with `dpkg -x`: headers under `sysroot/usr/include`. |
| `lib/` | One `libX.so` link per library, pointing at the runtime library the system already has (for example `lib/libGL.so` → `/usr/lib/x86_64-linux-gnu/libGL.so.1`). The links inside `sysroot/` point at files that only exist after a real install, so they are recreated here. |
| `bin/pkg-config` | A small stand-in for `pkg-config` (copied from `tools/pkg-config-standin`). The GUI libraries ask `pkg-config` where OpenGL and friends live; this one answers with the two folders above. |
| `mingw/` | The Windows cross-compiler, unpacked. It runs from there because GCC finds its own parts relative to where it sits. |

How the build uses it: the Makefile checks whether the system has the development files
(`pkg-config --exists gl x11 wayland-client xkbcommon`). If it does not, and the private
folder exists, it puts `bin/` first on `PATH` and sets `CGO_CFLAGS` and `CGO_LDFLAGS` to
`sysroot/usr/include` and `lib/`. Likewise `make windows` uses the system
`x86_64-w64-mingw32-gcc` when there is one and the private copy otherwise. `make info` shows
which is in effect, and `SIPDEV_FORCE=1` selects the private copy even when the system
packages are installed.

Once the real packages are installed, the private folder is ignored and can be deleted.
To run Go tools directly instead of through `make` while relying on the private folder, set
the same three variables yourself, or just use `make test`.

### Files worth knowing about

- `assets/` — files compiled into the program. `assets/icon/` holds the icon: `.ico` for
  Windows, `.icns` for the macOS bundle, PNG for the window icon, and the SVG source.
- `rsrc_windows_amd64.syso` — generated by `make windows` and not kept in git. It is the icon
  compiled into the Windows resource format; the Go linker automatically includes any
  `*_windows_amd64.syso` file in the main package, which is how the `.exe` gets its icon.
- `tools/pkg-config-standin` — only used by the no-root setup.

## Releases (GitHub Actions)

- `.github/workflows/ci.yml` runs the lint checks, a vulnerability scan, the tests under the race detector, and the
  Linux and Windows builds on every push and pull request.
- `.github/workflows/release.yml` runs when a tag starting with `v` is pushed:

  ```sh
  git tag v1.0.0
  git push origin v1.0.0
  ```

  It runs the tests, builds Linux, Windows and macOS (Intel and Apple Silicon), and publishes a
  GitHub release with the archives, a `SHA256SUMS.txt`, the checksums in the release notes,
  and a build-provenance attestation where the repository supports it. A tag containing a
  hyphen (`v1.0.0-rc1`) is published as a pre-release. Started by hand from the Actions tab,
  it builds everything and keeps the files as workflow artifacts without creating a release.

  Check a download with `sha256sum -c SHA256SUMS.txt`.

The macOS apps are ad-hoc signed, not signed with an Apple developer identity, so macOS asks
for confirmation on first start (right-click → Open). The Windows `.exe` is unsigned, so
SmartScreen may warn.

## Licence

SIP Tester is licensed under the **GNU General Public License v3.0** — see `LICENSE`.

Two bundled components are themselves under the GPL, which is why:

- **G.729** is [bcg729](https://github.com/BelledonneCommunications/bcg729), vendored in
  `media/g729` — GPLv3. Build with `-tags nog729` to leave it out.
- **AAC/M4A decoding** uses [go-faad2](https://github.com/llehouerou/go-faad2) (FAAD2) —
  GPL-2.0-or-later.

## Limits

- Outbound calls only.
- Blind transfer only; attended transfer is not implemented.
- Mid-call requests (hold, transfer, INFO) are not re-authenticated if the server challenges them.
- A `422 Session Interval Too Small` fails the call; raise the session timer and retry.
- Over IPv6, in-call requests are sent to the address packets came from rather than the
  Contact address, and STUN/TURN are not used.
- TCP/TLS traces are captured per socket read, so a large message may show as two rows.
- Running inside WSL2 puts the app behind WSL's NAT; for IP-authenticated trunks run the
  Windows build instead.
