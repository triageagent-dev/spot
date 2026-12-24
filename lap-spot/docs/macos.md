# Triage spot on macOS

Run in the folder of the unzipped kit (`make package SPOT=lap-spot` builds
`dist/triage-spot-macos-arm64.zip` and `-amd64.zip`). The binary is not
signed; if macOS refuses it, remove the download mark with
`xattr -d com.apple.quarantine triage-spot`.

```sh
# What the agent can read. Sends nothing. sudo also lists the system daemons.
sudo ./triage-spot --mode=host --host-health-check

# Run on its own, with the local page at http://127.0.0.1:8088
sudo sh install.sh

# Or join a core, with the values it shows for a new host key
sudo sh install.sh --core <core-host> --ca SHA256:<fp> --tenant <tenant-id> \
  --name <name> --key tak_<id>_<secret>

# A laptop: one computer in the core, sending only hardware findings, crashes
# and an application's unusual day
sudo sh install.sh --telemetry critical --core <core-host> --ca SHA256:<fp> \
  --tenant <tenant-id> --name <name> --key tak_<id>_<secret>

# Remove, with its identity and history
sudo sh uninstall.sh --purge
```

A laptop of a fleet reports over OTLP to a receiver instead, with a
certificate the core signs:

```sh
sudo sh install.sh --otlp <host:port> --token-file <file>
```

The file holds a key of kind **devices** of the workspace, with one use for
each laptop. The laptop makes its own key, in the Secure Enclave when the kit
holds `triage-spot-enclave` (`make package SPOT=lap-spot` builds it), else in a file for root
only. Enrolment and renewal are as on Windows (`docs/windows.md`); the
receiver must trust the core's agent CA.

The log is `/var/log/triage-spot.log`. `--host-health-file` with
`sample-failing.json` shows the warnings on a healthy Mac, marked
`(simulated)`.
