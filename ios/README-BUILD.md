# Building Oxygen Proxy (iOS)

## Current state: UI-only, no real VPN tunnel

The Network Extension target (`OxygenProxyTunnel`) and its WireGuardKit
dependency have been **temporarily removed**. They required capabilities
(Network Extension entitlement, App Group) that need a paid Apple Developer
account to provision properly, and a paid account isn't set up yet.

What's here now is a single target, **OxygenProxy** — the full SwiftUI app
(all views, Keychain storage, config fetching/parsing) with `TunnelManager`
(`OxygenProxy/Services/TunnelManager.swift`) swapped for a stub: `connect()`/
`disconnect()` just flip local `@Published` state instead of driving a real
`NETunnelProviderManager`. No real network traffic is tunneled. This lets UI
work continue and lets the app build/run in the Simulator (which the real
WireGuardKit integration couldn't — its Go bridge doesn't support the
Simulator SDK).

## Bringing the real tunnel back later

Once there's a paid account: re-add an `OxygenProxyTunnel` app-extension
target, bring back a WireGuardKit dependency (real integration notes —
Package.swift tools-version bug, a `WireGuardKitC.h` missing-include, and the
wg-quick parser being app-only upstream and needing `public` access when
moved into the package — are worth re-deriving or checking prior history
for), and swap `TunnelManager`'s stub bodies for real
`NETunnelProviderManager` calls. `StoredTunnelConfig.make` in
`Models/TunnelConfig.swift` also currently parses wg-quick text by hand
(just `Address`/`PrivateKey`, no crypto) — a real integration should go back
to parsing through WireGuardKit's `TunnelConfiguration` so the interface's
actual public key is used for `identifier`, not a local SHA-256 hash of the
private key.

## Prerequisites

- Xcode 15+ (this was developed against Xcode 26.6 / iOS SDK 26.5; anything
  with an iOS 15+ SDK should work)
- [XcodeGen](https://github.com/yonaskolb/XcodeGen) — `brew install xcodegen`

## Building

```
cd ios
xcodegen generate
open OxygenProxy.xcodeproj
```

Builds and runs in the iOS Simulator or on a device. For a device build
you'll still need to set your own Team ID under the target's "Signing &
Capabilities" tab (bundle ID is the placeholder `com.oxyproxy.app` —
change `PRODUCT_BUNDLE_IDENTIFIER` in `project.yml` if you want your own).

## Verification performed in this environment

- `xcodegen generate` succeeds and produces a well-formed `.xcodeproj` with
  just the `OxygenProxy` target.
- `xcodebuild build -scheme OxygenProxy -destination 'generic/platform=iOS
  Simulator' -configuration Debug CODE_SIGNING_ALLOWED=NO` **succeeds** — a
  full, real build with no errors and no warnings from the app's own code.
