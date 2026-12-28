# lap-spot

The spot of one computer: its hardware, crashes and applications, reported to the
core so a failure is seen before it happens.

| System | Installer | Guide |
|---|---|---|
| Linux | [linux/install.sh](linux/install.sh) | the script's own header |
| Windows | [windows/install.ps1](windows/install.ps1) | [docs/windows.md](docs/windows.md) |
| Mac | [macos/install.sh](macos/install.sh) | [docs/macos.md](docs/macos.md) |

The program is that of [k8s-spot](../k8s-spot) in host mode; this folder holds what
is a laptop's own: the installers, the Mac's key helper and the packages.

```sh
make package SPOT=lap-spot    # on a Mac: all three systems, into bin/lap-spot/
```

GitHub tests and publishes Linux and Windows. The Mac is tested and published from a
Mac, after the release:

```sh
git checkout lap-spot/v<version>
make release-mac V=<version>
```

The packages are tags of
`ghcr.io/triageagent-dev/spot`: `lin-`, `win-` and `mac-`, each with
`<version>-<arch>` and `latest-<arch>`. The install commands of the app read the
`latest` ones.

## What a laptop sends, and when

A change is sent when it happens: a part that fails, one that is well again, a new
part, a new version. A part that comes and goes is sent less and less often. When
nothing changes, a laptop sends one health check an hour while it is on. A reading that
moves while the part is well, such as how full a disk is, is no change.

## Who looks after a laptop

| Step | Who | What happens |
|---|---|---|
| 1 | IT | Installs the laptops with one key for all of them. Nobody is named and nobody types a password. |
| 2 | The shared spot | Gets the changes of every laptop and decides about them. IT sees all of them. |
| 3 | The person | May hand theirs over to a spot of their own. |
| 4 | Their spot | Is told of the laptop's changes and decides whether to tell them. IT goes on seeing the laptop's state and its problems. |
| 5 | The person or IT | Gives it back. It also goes back when the person's spot is off or removed, and when IT enrols the laptop anew. |

Device management runs the installer as root or as the system. The key comes from a file
only root can read:

```sh
sh install.sh --otlp <core-host>:443 --token-file <file>      # Mac, Linux
install.ps1 -Otlp <core-host>:443 -TokenFile <file>           # Windows
```

To hand a laptop over, the person gets a pass in the app and gives it to the program on
the laptop, without administrator rights:

```sh
triage-spot handover
```

(`triage-agent handover` on Linux, `& "$env:ProgramFiles\triage-spot\triage-spot.exe" handover` in PowerShell on Windows.) The pass is good for ten minutes and one laptop. The
program sends it to the shared spot signed with the laptop's key, so only somebody who is
signed in and at the laptop can take it over.

A new version is put in place with `--update` (`-Update`): the laptop keeps its settings,
its certificate and whose it is.
