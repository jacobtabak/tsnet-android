import org.gradle.api.DefaultTask
import org.gradle.api.file.ArchiveOperations
import org.gradle.api.file.ConfigurableFileCollection
import org.gradle.api.file.DirectoryProperty
import org.gradle.api.file.FileSystemOperations
import org.gradle.api.file.RegularFileProperty
import org.gradle.api.file.RelativePath
import org.gradle.api.provider.ListProperty
import org.gradle.api.provider.Property
import org.gradle.api.tasks.CacheableTask
import org.gradle.api.tasks.Input
import org.gradle.api.tasks.InputDirectory
import org.gradle.api.tasks.InputFile
import org.gradle.api.tasks.InputFiles
import org.gradle.api.tasks.Internal
import org.gradle.api.tasks.OutputDirectory
import org.gradle.api.tasks.OutputFile
import org.gradle.api.tasks.PathSensitive
import org.gradle.api.tasks.PathSensitivity
import org.gradle.api.tasks.TaskAction
import org.gradle.process.ExecOperations
import java.io.File
import javax.inject.Inject

/*
 * Building a Go package into an Android library with gomobile: UnpackGoSdk → GomobileBind → UnpackGoLibrary.
 */

/** Unpacks the Go distribution the build downloaded (a .zip on Windows, a .tar.gz elsewhere). */
abstract class UnpackGoSdk : DefaultTask() {
    @get:InputFiles
    @get:PathSensitive(PathSensitivity.NAME_ONLY)
    abstract val archive: ConfigurableFileCollection

    @get:OutputDirectory
    abstract val sdk: DirectoryProperty

    @get:Inject
    abstract val fs: FileSystemOperations

    @get:Inject
    abstract val archives: ArchiveOperations

    @TaskAction
    fun unpack() {
        val file = archive.singleFile
        fs.sync {
            from(if (file.name.endsWith(".zip")) archives.zipTree(file) else archives.tarTree(file))
            into(sdk)
        }
    }
}

/**
 * Builds the Go package into an AAR with gomobile. gomobile and gobind (which gomobile runs from the PATH) are built
 * first from the versions go.mod pins (its `tool` lines), so every machine builds the same thing.
 */
@CacheableTask
abstract class GomobileBind : DefaultTask() {
    @get:InputDirectory
    @get:PathSensitive(PathSensitivity.RELATIVE)
    abstract val sources: DirectoryProperty

    /** The unpacked distribution's `go` directory: tracked by [goVersion], not its 10,000 files. */
    @get:Internal
    abstract val goRoot: DirectoryProperty

    @get:Input
    abstract val goVersion: Property<String>

    @get:Internal
    abstract val sdkDirectory: DirectoryProperty

    @get:Internal
    abstract val ndkDirectory: DirectoryProperty

    @get:Input
    abstract val ndkVersion: Property<String>

    @get:Input
    abstract val androidApi: Property<Int>

    @get:Input
    abstract val targets: ListProperty<String>

    @get:Input
    abstract val tags: ListProperty<String>

    @get:Input
    abstract val javaPackage: Property<String>

    @get:Internal
    abstract val toolsDirectory: DirectoryProperty

    @get:OutputFile
    abstract val aar: RegularFileProperty

    @get:Inject
    abstract val exec: ExecOperations

    @TaskAction
    fun bind() {
        val exe = if (File.separatorChar == '\\') ".exe" else ""
        val goBin = goRoot.get().asFile.resolve("bin")
        val ndk = ndkDirectory.orNull?.asFile
        check(ndk != null && ndk.isDirectory) {
            "gomobile needs the Android NDK ${ndkVersion.get()}: install it with " +
                "sdkmanager \"ndk;${ndkVersion.get()}\" or Android Studio's SDK Manager"
        }
        val tools = toolsDirectory.get().asFile.apply { mkdirs() }
        val environment = mapOf(
            "GOROOT" to goRoot.get().asFile.path,
            // Exactly this Go, never one go.mod asks to download.
            "GOTOOLCHAIN" to "local",
            "GOFLAGS" to "-mod=readonly",
            "ANDROID_HOME" to sdkDirectory.get().asFile.path,
            "ANDROID_NDK_HOME" to ndk.path,
            "PATH" to listOf(tools.path, goBin.path, System.getenv("PATH")).joinToString(File.pathSeparator),
        )
        exec.exec {
            executable(goBin.resolve("go$exe"))
            args("build", "-o", tools.path + File.separator, "golang.org/x/mobile/cmd/gomobile", "golang.org/x/mobile/cmd/gobind")
            workingDir(sources.get().asFile)
            environment(environment)
        }
        exec.exec {
            executable(tools.resolve("gomobile$exe"))
            args(
                "bind",
                "-target=${targets.get().joinToString(",")}",
                "-androidapi", androidApi.get().toString(),
                "-javapkg", javaPackage.get(),
                "-tags", tags.get().joinToString(","),
                "-ldflags", "-s -w",
                "-trimpath",
                "-o", aar.get().asFile.path,
                ".",
            )
            workingDir(sources.get().asFile)
            environment(environment)
        }
    }
}

/** The AAR's Java API and native libraries, as a library module can take them (it can't depend on a local AAR). */
abstract class UnpackGoLibrary : DefaultTask() {
    @get:InputFile
    @get:PathSensitive(PathSensitivity.NONE)
    abstract val aar: RegularFileProperty

    @get:OutputFile
    abstract val classesJar: RegularFileProperty

    @get:OutputDirectory
    abstract val jniLibs: DirectoryProperty

    @get:Inject
    abstract val fs: FileSystemOperations

    @get:Inject
    abstract val archives: ArchiveOperations

    @TaskAction
    fun unpack() {
        val aarFile = aar.get().asFile
        fs.sync {
            from(archives.zipTree(aarFile)) {
                include("jni/**")
                // jni/arm64-v8a/libgojni.so → arm64-v8a/libgojni.so
                eachFile { relativePath = RelativePath(true, *relativePath.segments.drop(1).toTypedArray()) }
                includeEmptyDirs = false
            }
            into(jniLibs)
        }
        fs.copy {
            from(archives.zipTree(aarFile)) { include("classes.jar") }
            into(classesJar.get().asFile.parentFile)
        }
    }
}

/**
 * The licenses of everything the bound library compiles in, for the AAR (their licenses ask binary copies to carry
 * them): every module the package and gomobile's runtime (golang.org/x/mobile/bind) depend on, as built for Android,
 * each module's license files from its root, and Go's own for its standard library.
 */
@CacheableTask
abstract class GoLicenses : DefaultTask() {
    @get:InputDirectory
    @get:PathSensitive(PathSensitivity.RELATIVE)
    abstract val sources: DirectoryProperty

    /** The unpacked distribution's `go` directory: tracked by [goVersion]. */
    @get:Internal
    abstract val goRoot: DirectoryProperty

    @get:Input
    abstract val goVersion: Property<String>

    @get:Input
    abstract val tags: ListProperty<String>

    /** The library's own license, first. */
    @get:InputFile
    @get:PathSensitive(PathSensitivity.NONE)
    abstract val ownLicense: RegularFileProperty

    /** Assets for the AAR: the notices are tsnet-android/THIRD_PARTY_NOTICES.txt in it. */
    @get:OutputDirectory
    abstract val assets: DirectoryProperty

    @get:Inject
    abstract val exec: ExecOperations

    @TaskAction
    fun collect() {
        val exe = if (File.separatorChar == '\\') ".exe" else ""
        val root = goRoot.get().asFile
        val listed = java.io.ByteArrayOutputStream()
        exec.exec {
            executable(root.resolve("bin/go$exe"))
            args(
                "list", "-deps", "-tags", tags.get().joinToString(","),
                "-f", "{{if .Standard}}std{{else}}{{with .Module}}{{.Path}}\t{{.Version}}\t{{.Dir}}{{end}}{{end}}",
                ".", "golang.org/x/mobile/bind/java", "golang.org/x/mobile/bind/seq",
            )
            workingDir(sources.get().asFile)
            environment(
                mapOf(
                    "GOROOT" to root.path, "GOTOOLCHAIN" to "local", "GOFLAGS" to "-mod=readonly",
                    "GOOS" to "android", "GOARCH" to "arm64", "CGO_ENABLED" to "1",
                ),
            )
            standardOutput = listed
        }
        val modules = listed.toString().lines().filter { it.isNotBlank() }.toSortedSet()
        val licenseName = Regex("(?i)^(licen[cs]e|copying|notice|patents)(\\..*)?$")
        val text = buildString {
            append("tsnet-android\n\n").append(ownLicense.get().asFile.readText().trim()).append("\n")
            for (line in modules) {
                val fields = line.split('\t')
                // The library's own module (no version): its license is the first one.
                if (line != "std" && fields.getOrNull(1).isNullOrEmpty()) continue
                val name = if (line == "std") "Go (the standard library and runtime) ${goVersion.get()}" else "${fields[0]} ${fields[1]}"
                val dir = if (line == "std") root else File(fields[2])
                val files = dir.listFiles { f -> f.isFile && licenseName.matches(f.name) }.orEmpty().sortedBy { it.name }
                check(files.isNotEmpty()) { "No license file in $dir ($name)" }
                append("\n").append("=".repeat(80)).append("\n").append(name).append("\n")
                files.forEach { append("\n").append(it.readText().trim()).append("\n") }
            }
        }
        assets.get().asFile.resolve("tsnet-android/THIRD_PARTY_NOTICES.txt").apply { parentFile.mkdirs() }.writeText(text)
    }
}
