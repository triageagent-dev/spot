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

## A person's laptop

The certificate of a laptop can name the person it belongs to. Their own spot is then
told of its changes and decides whether to tell them, and what those who look after the
laptops have to know goes to the core.

| Who installs | Key | Owner |
|---|---|---|
| The person | their own, from the app; for one laptop | the person |
| The company, on many laptops | one key for all, minted with `ownerNamed` | `--owner`, which the core turns into the person (`spots.personal.devices.owner` of its policy) |

Device management runs the installer as root or as the system, so nobody is asked for a
password. The key comes from a file only root can read:

```sh
sh install.sh --otlp <core-host>:443 --token-file <file> --owner auto      # Mac, Linux
install.ps1 -Otlp <core-host>:443 -TokenFile <file> -Owner auto            # Windows
```

`auto` finds the owner where device management leaves it:

| System | Where |
|---|---|
| Windows | the account that joined the computer to Entra ID |
| Mac | the key `owner` of a configuration profile for `dev.triageagent.spot`, filled in by the management's own variable for the user's address |
| Linux | the first line of `/etc/triage-agent/owner` |

With no owner found the laptop is installed all the same and has none. A person can add
theirs later by installing with a key of their own.

A new version is put in place with `--update` (`-Update`): the laptop keeps its settings,
its certificate and its owner.
