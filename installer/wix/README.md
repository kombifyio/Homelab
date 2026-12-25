# Windows installer

The public Windows release contains two WiX v4 MSI and Burn bootstrapper pairs,
built from the same stage (`Homelab.wxs` with `InstallScope`, platform-o5ul20).
The package with the kombify account adds `-Cloud` after `kombify-Homelab`:

- `kombify-Homelab-Setup.exe` and `kombify-Homelab-x64.msi` are the default
  downloads: a per-user installation below
  `%LOCALAPPDATA%\Programs\kombify\homelab`, registered in HKCU, that never asks
  for administrator rights. They refuse to install beside an all-users
  installation of the same edition. Only this installation updates itself.
- `kombify-Homelab-Machine-Setup.exe` and `kombify-Homelab-Machine-x64.msi`
  are the all-users package for managed or IT deployment: below
  `%ProgramFiles%\kombify\homelab`, registered in HKLM, with one elevation at
  install. They keep the upgrade codes of every earlier release, so an existing
  all-users installation upgrades only through them. They never update
  themselves; the administrator deploys new versions.
- Each setup is the user-facing bootstrapper and chains the exact MSI of its
  scope; Burn takes the bundle's scope from that MSI.
- `install-windows-client.ps1` and the ZIP remain the portable/development
  path.

Both packages are called "Homelab Runtime". The setup window says under its
title whether it is the one with the kombify account or the one without, the
publisher says it in the list of installed apps, and the Start menu entry says
it only when the other package is already installed.

The setup window is a theme of the WiX standard bootstrapper (`theme/thm.xml`
and its pictures, texts in `loc/*.wxl`). It has one light look: that
bootstrapper does not follow the dark mode of Windows. The build makes the
copies for Arabic (mirrored) and Chinese (its own typeface).

Private Delivery signs the first-party executables before WiX runs, builds
the MSI alone (`-Part Msi`) and signs it, builds the Burn setup from the signed
MSI (`-Part Bundle`), then detaches the Burn engine (`wix burn detach`), signs
it, reattaches it (`wix burn reattach`) and signs the setup last. A setup with
an attached container that is signed in place without the detach and reattach
cannot install. Local packaging and the public self-host export build both at
once (`-Part All`), stay unsigned and still write `UNSIGNED-WINDOWS-RELEASE.txt`.

The MSI installs only the staged application in its scope's folder.
Runtime data and Credential Manager
entries live below `%LOCALAPPDATA%\kombify\techstack-client`; major upgrades
and uninstall remove the installed binaries and Start Menu shortcut but retain
that user state. Use `scripts/uninstall-windows-client.ps1 -RemoveState` for an
explicit state removal.

The per-user MSI adds no firewall rule: a per-user package cannot write the
machine's firewall policy. In a per-user installation without an account, the first
time the person turns on private-LAN enrollment, Windows Defender Firewall asks
once whether the runtime may accept connections on private networks; allowing
it needs an administrator's consent, and declining leaves enrollment blocked
while everything else keeps working. The runtime itself still answers only
private addresses and the enrollment routes on that port. Windows keeps its
answer as a firewall rule for `homelab.exe`. A person who removes Homelab
Runtime is asked once for an administrator's consent to delete that rule;
declining keeps it, and a quiet removal does not ask.

The all-users MSI without an account owns one inbound Windows Firewall exception for `TCP/5264`, limited to
the `Private` profile and `LocalSubnet`. It removes the rule on uninstall, together with those Windows wrote for
`homelab.exe`. The
runtime still keeps the listener closed until the authenticated local user
explicitly enables private-LAN enrollment in the client; the rule alone does
not expose a service.

Build from a staged package with PowerShell 7.5+ and WiX 4.0.6:

```powershell
dotnet tool install --global wix --version 4.0.6
wix extension add WixToolset.Bal.wixext/4.0.6
wix extension add WixToolset.Firewall.wixext/4.0.6
pwsh -File .\installer\wix\build-windows-installer.ps1 `
  -StageDir .\dist\windows-client\stage `
  -Version 0.0.0
```

Known, accepted behaviour (platform-o5ul20 review): the per-user package refuses to install beside an all-users
installation of the same edition, but the all-users `-Machine` package does not refuse an existing per-user one. An
administrator who deploys `-Machine` on a machine where a person already installed per user ends up with two
products; the person's per-user copy keeps updating itself, the `-Machine` copy never does. Uninstall the per-user
copy first when switching a machine to managed deployment. The Burn bundle takes its scope from the chained MSI; a
wrong inference fails the Delivery install check (it asserts the registration hive), it never publishes.

## Standard-account proof

Run `scripts/test-windows-setup-standard-user.ps1` from the elevated fleet SSH
session, supplying `-UserName`, `-SetupPath`, `-MsiPath`, `-DesktopEdition`, the
verified release's `-ExpectedSetupSha256`, and a fresh `-LogDir` below that test
user's profile. Feed its password only on stdin through the governed custody
route. Both artifact paths must be readable by the test user. The launcher
retains `result.json`, `proof.txt`, and the Burn/MSI install and uninstall logs.

This runs the existing signed setup check with a non-administrator interactive
token, on a private desktop; it preserves the console session and changes no
logon rights or service/DCOM permissions. A Password or S4U scheduled task is a
batch logon and cannot prove this path: the default Windows Installer DCOM
launch ACL admits interactive users, not batch users. On EliteDesk G6 this
produced MSI `1601`/`0x80070005` before any package action, paired with System
DistributedCOM event `10016` for `{000C101C-0000-0000-C000-000000000046}`.
