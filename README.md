# tsnet-android

A [Tailscale](https://tailscale.com) node inside your Android app's own process, as a prebuilt AAR. Your app reaches
its tailnet without the Tailscale app, without a VPN (so it never takes Android's one VPN slot), and without anyone
having a Tailscale account on the device: give the node an auth key and it joins.

It's Tailscale's [tsnet](https://tailscale.com/kb/1244/tsnet) (WireGuard and a TCP/IP stack in user space), built
with gomobile, plus what it takes to make it work as an Android app:

- **A SOCKS5 proxy on loopback** that reaches peers on the tailnet only, over TCP, through WireGuard, and only with
  its password (every app on the device can reach loopback). Point OkHttp (or anything that speaks SOCKS5) at it for
  tailnet addresses. An address in Tailscale's range that isn't a peer is refused, never sent out on the device's
  own network (tsnet's own dialer does that on Android, and 100.64.0.0/10 is also carriers' NAT space).
- **Android's network changes**: tsnet built for Android only looks for a new network every 10 minutes, counting on
  the app to say. `Node.networkChanged` is how you say, so a switch from Wi-Fi to mobile data doesn't leave the node
  on a network that's gone. The node reports that network to Tailscale as the device's interface (an app can't list
  them), so Tailscale sees the switch and moves its connections.
- **Android's sandbox**: apps can't open the netlink socket Go's `net.Interfaces` needs, and have no
  `/etc/resolv.conf` (Tailscale's `feature/androidbin`).
- **Status as JSON**, and a listener told whenever it may have changed.
- **ProGuard rules**: gomobile's classes are called from native code by name, and R8 would strip them.

Not affiliated with or endorsed by Tailscale Inc. It's used by [Couchbot](https://github.com/jacobtabak/couchbot).

## Adding it

Each release has the AAR as an asset: `tsnet-android-<version>.aar`, with arm64-v8a, armeabi-v7a and x86_64 (the
emulator). Gradle can download it from there by version:

```kotlin
// settings.gradle.kts
dependencyResolutionManagement {
    repositories {
        ivy("https://github.com/jacobtabak/tsnet-android/releases/download") {
            patternLayout { artifact("v[revision]/[artifact]-[revision].[ext]") }
            metadataSources { artifact() }
            content { includeModule("io.github.jacobtabak", "tsnet-android") }
        }
    }
}

// build.gradle.kts
dependencies {
    implementation("io.github.jacobtabak:tsnet-android:0.1.0@aar")
}
```

It needs Android 10 (API 29) or later. An app can hold only one gomobile library: each brings its own `go.*` classes
and `libgojni.so`, which would clash.

The native library is about 18 MB per ABI (uncompressed). To ship only phones' ABIs in a release build:
`ndk { abiFilters += listOf("arm64-v8a", "armeabi-v7a") }`.

## Using it

```kotlin
import io.github.jacobtabak.tsnet.Listener
import io.github.jacobtabak.tsnet.Tsnet

// dir keeps the node's identity: it joins once and stays a member. Use noBackupFilesDir, so a backup restored on
// another device doesn't bring this one's keys along.
val node = Tsnet.start(
    context.noBackupFilesDir.resolve("tailnet").path,
    "my-app-pixel-9",           // its name in the tailnet's machine list
    authKey,                    // "" to sign in at the URL Status reports instead
    "app", proxyPassword,       // the proxy's sign-in: random, new each time the app starts
    object : Listener {
        // On one of the node's goroutines, possibly before start returns: signal something that then reads
        // node.status() (off the main thread). Return quickly, and never throw.
        override fun changed() { changes.trySend(Unit) }
    },
)

node.status()      // {"state":"Running","ips":["100.101.102.103"],"health":[],"authUrl":"…","error":"…"}
node.proxyPort()   // the SOCKS5 proxy, on 127.0.0.1 (not ::1)
node.networkChanged("wlan0", "192.168.1.1")  // the new default network's interface and gateway; "" for none
node.close()       // off the tailnet until it's started again
node.logout()      // off the tailnet for good (gives up its key), then closes; delete dir afterwards
```

`state` is Tailscale's: `NoState`, `NeedsLogin` (sign in at `authUrl`), `NeedsMachineAuth` (approve it in the admin
console), `Starting`, `Running`, `Stopped`. `error` is why it last failed to join (a refused auth key), if it did.

Sending tailnet addresses through the proxy with OkHttp:

```kotlin
val proxySelector = object : ProxySelector() {
    override fun select(uri: URI): List<Proxy> =
        if (isTailnetAddress(uri.host)) {   // 100.64.0.0/10, fd7a:115c:a1e0::/48, or a name ending .<tailnet>.ts.net
            listOf(Proxy(Proxy.Type.SOCKS, InetSocketAddress(InetAddress.getByAddress(byteArrayOf(127, 0, 0, 1)), node.proxyPort().toInt())))
        } else {
            listOf(Proxy.NO_PROXY)
        }
    override fun connectFailed(uri: URI, address: SocketAddress, e: IOException) = Unit
}
val client = OkHttpClient.Builder().proxySelector(proxySelector).build()

// Java's SOCKS client asks the default Authenticator for the proxy's sign-in: answer only for this proxy.
Authenticator.setDefault(object : Authenticator() {
    override fun getPasswordAuthentication() =
        if (requestingProtocol == "SOCKS5" && requestingPort == node.proxyPort().toInt()) {
            PasswordAuthentication("app", proxyPassword.toCharArray())
        } else null
})
```

The proxy takes a peer's address or its whole MagicDNS name (`machine.tailnet.ts.net`; never the machine name alone,
which a node shared in from another tailnet could answer to), and TCP only. A name is resolved from the node's network
map alone (kept in memory as the node hears of it), never the device's DNS or the internet, and the address goes
through the same checks as one given by number, so an HTTPS client can reach a peer by the name on its certificate
(Tailscale Serve's): send the name through the proxy unresolved (OkHttp does, for a host its `ProxySelector` sends to
a SOCKS proxy) rather than looking it up on the device. A connection to a peer waits up to 15 s while the node starts
(it knows no peers until it has its network map), then fails; one to an address that isn't a peer of a running node
fails at once, and one to a name no peer has after half a second (a peer that has only just joined gets that long to
appear). The proxy holds 512 connections at most, and closes one that hasn't finished its SOCKS handshake
within 25 s.

Telling the node about network changes: follow the best network that isn't a VPN (with the Tailscale app's VPN on,
the default network is the VPN, which stays the same when Wi-Fi gives way to mobile data):

```kotlin
val request = NetworkRequest.Builder()
    .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
    .addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
    .build()
connectivityManager.registerBestMatchingNetworkCallback(request, object : ConnectivityManager.NetworkCallback() {
    override fun onLinkPropertiesChanged(network: Network, link: LinkProperties) {
        val gateway = link.routes.firstOrNull { it.isDefaultRoute && it.hasGateway() }?.gateway?.hostAddress
        node.networkChanged(link.interfaceName.orEmpty(), gateway.orEmpty())
    }
    override fun onLost(network: Network) = node.networkChanged("", "")
}, handler)
```

(`registerBestMatchingNetworkCallback` is Android 12+; before that, `registerDefaultNetworkCallback`.) This needs
`ACCESS_NETWORK_STATE`. Starting with no network at all fails (Tailscale finds no interface): start again once there
is one.

Release assets can be replaced under the same tag, so pin the AAR's sha256 with Gradle's
[dependency verification](https://docs.gradle.org/current/userguide/dependency_verification.html) (each release
publishes it beside the AAR; releases from v0.2.0 on are immutable).

## Building it

Only the NDK is needed: the build downloads Go, and builds gomobile at the version `go.mod` pins.

```bash
sdkmanager "ndk;30.0.16248370"
./gradlew :tsnet:assembleRelease    # tsnet/build/outputs/aar/tsnet-release.aar
```

The Go source is `tsnet/src/main/go`; Tailscale's version is in its `go.mod`. Pushing a tag `v<version>` builds the
AAR on GitHub Actions and publishes the release.

## License

BSD 3-Clause (`LICENSE`). The AAR compiles in Tailscale (BSD 3-Clause), wireguard-go (MIT), gVisor (Apache 2.0), Go
and its standard library (BSD 3-Clause) and their dependencies, each under its own license. Their licenses ask that
copies of the binary carry them: the AAR has them all as an asset, `tsnet-android/THIRD_PARTY_NOTICES.txt`, which
ends up in your app's assets (show it with your app's other open-source licenses), and each release has it too.
