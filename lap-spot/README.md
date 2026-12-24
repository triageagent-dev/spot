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
