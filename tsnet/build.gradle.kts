plugins {
    id("com.android.library")
}

/**
 * A Tailscale node for Android apps: Tailscale's tsnet in Go (src/main/go), built with gomobile into a Java API
 * (classes.jar) and a native library per ABI, packaged as an AAR with its ProGuard rules and permissions.
 * Nothing to install but the NDK: the build downloads Go, and gomobile is built from the version go.mod pins.
 */

/** The Go toolchain the build downloads, and the NDK gomobile compiles with (sdkmanager "ndk;<version>"). */
val goToolchain = "1.27.4"
val ndkRelease = "30.0.16248370"
/** The oldest Android the library runs on (gomobile's -androidapi). */
val minAndroidApi = 29

android {
    namespace = "io.github.jacobtabak.tsnet"
    compileSdk = 37
    ndkVersion = ndkRelease
    defaultConfig {
        minSdk = minAndroidApi
        consumerProguardFiles("consumer-rules.pro")
    }
}

// Go for the machine that builds (Windows, macOS or Linux), from go.dev (see settings.gradle.kts).
val hostOs = System.getProperty("os.name").lowercase().let {
    when {
        it.contains("windows") -> "windows"
        it.contains("mac") -> "darwin"
        else -> "linux"
    }
}
val hostArch = if (System.getProperty("os.arch") in setOf("aarch64", "arm64")) "arm64" else "amd64"
val goArchive = if (hostOs == "windows") "zip" else "tar.gz"

val goDistribution: Configuration = configurations.create("goDistribution") {
    isCanBeConsumed = false
    isTransitive = false
}
dependencies { goDistribution("dev.golang:go:$goToolchain:$hostOs-$hostArch@$goArchive") }

val unpackGo = tasks.register<UnpackGoSdk>("unpackGo") {
    archive.from(goDistribution)
    sdk = layout.buildDirectory.dir("go/sdk")
}

val bindGo = tasks.register<GomobileBind>("bindGo") {
    sources = layout.projectDirectory.dir("src/main/go")
    goRoot = unpackGo.flatMap { it.sdk.dir("go") }
    dependsOn(unpackGo)
    goVersion = goToolchain
    sdkDirectory = androidComponents.sdkComponents.sdkDirectory
    ndkDirectory = androidComponents.sdkComponents.ndkDirectory
    ndkVersion = ndkRelease
    androidApi = minAndroidApi
    // Phones (arm64), older phones and most TV sticks (32-bit arm), and the emulator (x86_64). An app can leave out
    // the ones it doesn't ship (abiFilters).
    targets = listOf("android/arm64", "android/arm", "android/amd64")
    // ts_omit_logtail: the node keeps its logs on the device (tsnet otherwise uploads them to log.tailscale.com).
    // The others leave out what a node that only dials out never uses, for a smaller library.
    tags = listOf(
        "ts_omit_logtail", "ts_omit_ssh", "ts_omit_taildrop", "ts_omit_tailnetlock", "ts_omit_relayserver",
        "ts_omit_capture", "ts_omit_drive", "ts_omit_webclient", "ts_omit_serve", "ts_omit_clientupdate",
        "ts_omit_aws", "ts_omit_bird", "ts_omit_tap", "ts_omit_kube", "ts_omit_completion",
        "ts_omit_debugportmapper", "ts_omit_wakeonlan", "ts_omit_appconnectors", "ts_omit_netlog",
    )
    // The Go package tsnet becomes io.github.jacobtabak.tsnet (Tsnet.start, Node, Listener).
    javaPackage = "io.github.jacobtabak"
    toolsDirectory = layout.buildDirectory.dir("go/tools")
    aar = layout.buildDirectory.file("go/gomobile.aar")
}

// What the AAR compiles in, with their licenses: assets/tsnet-android/THIRD_PARTY_NOTICES.txt in the app.
val goLicenses = tasks.register<GoLicenses>("goLicenses") {
    sources = layout.projectDirectory.dir("src/main/go")
    goRoot = unpackGo.flatMap { it.sdk.dir("go") }
    dependsOn(unpackGo)
    goVersion = goToolchain
    tags = bindGo.flatMap { it.tags }
    ownLicense = rootProject.layout.projectDirectory.file("LICENSE")
    assets = layout.buildDirectory.dir("go/notices")
}

val unpackGoLibrary = tasks.register<UnpackGoLibrary>("unpackGoLibrary") {
    aar = bindGo.flatMap { it.aar }
    classesJar = layout.buildDirectory.file("go/lib/classes.jar")
    jniLibs = layout.buildDirectory.dir("go/jniLibs")
}

dependencies { implementation(files(unpackGoLibrary.flatMap { it.classesJar })) }

androidComponents.onVariants { variant ->
    variant.sources.jniLibs?.addGeneratedSourceDirectory(unpackGoLibrary, UnpackGoLibrary::jniLibs)
    variant.sources.assets?.addGeneratedSourceDirectory(goLicenses, GoLicenses::assets)
}
