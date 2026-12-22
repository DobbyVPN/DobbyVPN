import java.security.MessageDigest
import java.io.File
import java.util.Properties
import org.gradle.api.file.DirectoryProperty
import org.gradle.api.tasks.OutputDirectory
import org.gradle.api.tasks.PathSensitivity
import org.gradle.api.tasks.Sync
import org.jetbrains.kotlin.gradle.dsl.JvmTarget

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.plugin.compose")
}

abstract class GeneratedSourceSync : Sync() {
    @get:OutputDirectory
    abstract val generatedDirectory: DirectoryProperty

    init {
        into(generatedDirectory)
    }
}

val repoRoot = rootProject.projectDir.parentFile.parentFile
val goModule = repoRoot.resolve("core")
val distributionLicenseAssets = layout.buildDirectory.dir("generated/distribution-license-assets")
val pinnedAndroidNdkVersion = "28.1.13356709"
fun nonBlankEnvironment(name: String) =
    providers.environmentVariable(name)
        .map(String::trim)
        .filter { it.isNotEmpty() }
fun nonBlankGradleProperty(name: String) =
    providers.gradleProperty(name)
        .map(String::trim)
        .filter { it.isNotEmpty() }
// The caller must pass the exact Go executable selected during toolchain
// preparation. Do not infer it from ambient environment: Gradle may run in a
// separate process with a different PATH.
val goBinary = nonBlankGradleProperty("dobbyGoBinary")
val expectedGoVersion = repoRoot.resolve(".go-version").readText().trim()

val validateGoToolchain by tasks.registering {
    doLast {
        val executable = File(goBinary.get())
        check(executable.isFile && executable.canExecute()) {
            "dobbyGoBinary must name an executable Go tool: ${executable.absolutePath}"
        }
        val process = ProcessBuilder(executable.absolutePath, "env", "GOVERSION")
            .directory(goModule)
            .redirectErrorStream(true)
            .apply {
                environment()["GOTOOLCHAIN"] = "local"
                environment()["GOFLAGS"] = "-trimpath -buildvcs=false"
            }
            .start()
        val observed = process.inputStream.bufferedReader().use { it.readText().trim() }
        check(process.waitFor() == 0 && observed == "go$expectedGoVersion") {
            "dobbyGoBinary GOVERSION must be go$expectedGoVersion, got ${observed.ifEmpty { "<empty>" }}"
        }
    }
}

val localSdkRoot = providers.provider {
    val properties = Properties()
    val localProperties = rootProject.projectDir.resolve("local.properties")
    if (localProperties.isFile) {
        localProperties.inputStream().use { stream -> properties.load(stream) }
    }
    properties.getProperty("sdk.dir").orEmpty()
}
val androidSdkRoot = nonBlankEnvironment("ANDROID_SDK_ROOT")
    .orElse(nonBlankEnvironment("ANDROID_HOME"))
    .orElse(localSdkRoot.map(String::trim).filter { it.isNotEmpty() })
val ndkHome = nonBlankEnvironment("ANDROID_NDK_HOME")
    .orElse(nonBlankEnvironment("ANDROID_NDK_ROOT"))
    .orElse(androidSdkRoot.map { File(it, "ndk/$pinnedAndroidNdkVersion").absolutePath })
    .orElse("")
val releaseVersionName: String = nonBlankGradleProperty("android.injected.version.name")
    .orElse(nonBlankGradleProperty("versionName")).get()
    ?: error("versionName is required for the Android manifest")
val releaseVersionCode: Int = nonBlankGradleProperty("android.injected.version.code")
    .orElse(nonBlankGradleProperty("versionCode")).map(String::toInt).get()
    ?: error("versionCode is required for the Android manifest")
val sourceCommit = providers.gradleProperty("projectRepositoryCommit").getOrElse("N/A")
val copyLicenseAssets by tasks.registering(GeneratedSourceSync::class) {
    from(repoRoot) {
        include("LICENSE", "THIRD_PARTY_NOTICES", "LICENSES/**")
        into("licenses")
    }
    generatedDirectory.set(distributionLicenseAssets)
}

android {
    namespace = "com.dobby.vpn"
    compileSdk {
        version = release(37) {
            minorApiLevel = 1
        }
    }
    ndkVersion = pinnedAndroidNdkVersion
    ndkPath = ndkHome.get()

    defaultConfig {
        applicationId = providers.gradleProperty("packageName").get()
        minSdk = 26
        targetSdk = 35
        this.versionCode = releaseVersionCode
        this.versionName = releaseVersionName
        buildConfigField("String", "PROJECT_REPOSITORY_COMMIT", "\"$sourceCommit\"")
        buildConfigField(
            "String",
            "PROJECT_REPOSITORY_COMMIT_LINK",
            "\"https://github.com/DobbyVPN/DobbyVPN/tree/$sourceCommit\"",
        )
    }

    buildTypes {
        debug {
            applicationIdSuffix = ".debug"
            isDebuggable = true
            isJniDebuggable = true
        }
        release {
            isMinifyEnabled = false
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
    }

    packaging {
        jniLibs {
            useLegacyPackaging = true
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    buildFeatures {
        buildConfig = true
        compose = true
    }
}

tasks.configureEach {
    if (name == "packageRelease") {
        val apkNormalizer = repoRoot.resolve(".github/scripts/android/normalize_android_apk.py")
        val androidDependencySpec = repoRoot.resolve(".github/scripts/android/dependency-spec.json")
        val dependencyResolver = repoRoot.resolve(".github/scripts/android/android_dependency_provenance.py")
        val payloadVerifier = repoRoot.resolve(".github/scripts/android/verify_android_reproducibility.py")
        inputs.files(apkNormalizer, androidDependencySpec, dependencyResolver, payloadVerifier)
            .withPathSensitivity(PathSensitivity.RELATIVE)
        doLast {
            val apk = layout.buildDirectory.file("outputs/apk/release/app-release-unsigned.apk").get().asFile
            check(apk.isFile) { "Gradle did not produce the unsigned release APK: $apk" }
            val sdkRoot = androidSdkRoot.orNull?.takeIf { it.isNotBlank() }
                ?: error("ANDROID_SDK_ROOT (or ANDROID_HOME) is required to normalize the release APK")
            val process = ProcessBuilder(
                "python3",
                apkNormalizer.absolutePath,
                "--apk",
                apk.absolutePath,
                "--sdk-root",
                sdkRoot,
            ).directory(repoRoot).inheritIO().start()
            val exitCode = process.waitFor()
            check(exitCode == 0) { "Android APK normalization failed with exit code $exitCode" }
        }
    }
}

kotlin {
    compilerOptions {
        jvmTarget = JvmTarget.fromTarget("17")
    }
}

val downloadGoModules by tasks.registering(Exec::class) {
    dependsOn(validateGoToolchain)
    doFirst {
        commandLine(goBinary.get(), "mod", "download")
    }
    workingDir(goModule)
    environment("GOTOOLCHAIN", "local")
    environment("GOFLAGS", "-trimpath -buildvcs=false")
}

// Go 1.27 rejects even empty LLVM linker-option sections. These two v1.0.2
// archives have 154 such sections each, all zero-length. Only transform those
// exact inputs, in a private module copy. Go still validates the resulting ELF.
fun prepareAndroidBridge(go: String, module: File, work: File, tools: File, abi: String): File {
    val hashes = when (abi) {
        "arm64-v8a" -> "7199faf53994b7c0e80859eb1684c988c1ae0c8400a447b2dfce3e8474549774" to
            "bb6d27b0caefb97e555eaa8f785af56f0b21e78e33960ff8bfbfba9a43993ced"
        "x86_64" -> "2cb3aef3d6ea6da8193048b6ce5bf3f94c707daac16da3d935d3b3a2e356001f" to
            "9899f6997f0a296e9661a1a0457174dded6b3a9a749b05aa2d10e049902a7acf"
        else -> error("Unsupported bridge ABI: $abi")
    }
    fun runTool(vararg args: String): String {
        val process = ProcessBuilder(*args).directory(module).apply {
            environment()["GOTOOLCHAIN"] = "local"
            environment()["GOENV"] = "off"
            environment()["GOWORK"] = "off"
            environment()["GOFLAGS"] = ""
            redirectError(ProcessBuilder.Redirect.INHERIT)
        }.start()
        val output = process.inputStream.bufferedReader().use { it.readText().trim() }
        check(process.waitFor() == 0) { "Android bridge preparation failed: ${args.first()}" }
        return output
    }
    fun verify(file: File, expected: String) {
        val digest = MessageDigest.getInstance("SHA-256")
        file.inputStream().buffered().use { input ->
            val buffer = ByteArray(65536)
            while (true) {
                val n = input.read(buffer)
                if (n < 0) break
                digest.update(buffer, 0, n)
            }
        }
        check(digest.digest().joinToString("") { "%02x".format(it) } == expected) {
            "Unexpected $abi bridge archive. Review the pinned dependency before updating the build."
        }
    }

    val source = File(runTool(go, "list", "-mod=readonly", "-m", "-f", "{{.Dir}}", "trusttunnel-go"))
    check(source.isAbsolute && source.isDirectory)
    val archive = "lib/android/$abi/libdobby_bridge.a"
    val input = source.resolve(archive)
    verify(input, hashes.first)
    val bridge = work.resolve("bridge")
    if (bridge.exists()) check(bridge.deleteRecursively())
    for (name in listOf("manager", "log", "dobby_bridge", "go.mod", "go.sum")) {
        check(source.resolve(name).copyRecursively(bridge.resolve(name)))
    }
    val output = bridge.resolve(archive)
    output.parentFile.mkdirs()
    runTool(tools.resolve("bin/llvm-objcopy").absolutePath, "--remove-section=.linker-options",
        input.absolutePath, output.absolutePath)
    verify(output, hashes.second)
    val mod = module.resolve("go.mod").copyTo(work.resolve("android.mod"), overwrite = true)
    module.resolve("go.sum").copyTo(work.resolve("android.sum"), overwrite = true)
    // Go records replacements in binary metadata even with -trimpath.
    val relativeBridge = bridge.relativeTo(module).invariantSeparatorsPath
    runTool(go, "mod", "edit", "-modfile=$mod", "-replace=trusttunnel-go=$relativeBridge")
    return mod
}

val api = providers.gradleProperty("android.ndk.api").orElse("26")
val abis = mapOf(
    "arm64-v8a" to ("arm64" to "aarch64-linux-android"),
    "x86_64" to ("amd64" to "x86_64-linux-android"),
)
val backendInputs = fileTree(goModule) { include("**/*.go", "go.mod", "go.sum") }
val goBuildRoot = layout.buildDirectory.dir("generated/go-build")
val backendTasks = listOf("release", "debug").flatMap { variant ->
    abis.map { (androidAbi, pair) ->
        val (goArch, triple) = pair
        tasks.register<Exec>("buildGoBackend_${variant}_${androidAbi.replace('-', '_')}") {
            dependsOn(validateGoToolchain, downloadGoModules)
            inputs.files(backendInputs)
            inputs.property("releaseVersionName", releaseVersionName)
            inputs.property("sourceCommit", sourceCommit)
            inputs.property("androidApi", api)
            inputs.property("goVersion", expectedGoVersion)
            inputs.file(goBinary).withPropertyName("goCompiler")
            inputs.property("ndkVersion", pinnedAndroidNdkVersion)
            inputs.file(ndkHome.map { File(it, "source.properties") })
                .withPropertyName("ndkRevision")
            outputs.file(layout.buildDirectory.file("generated/go-libs/$variant/$androidAbi/libdobby_vpn.so"))
            doFirst {
                check(ndkHome.get().isNotBlank()) {
                    "ANDROID_NDK_HOME (or ANDROID_NDK_ROOT) is required to build the shared Go Android backend"
                }
                val ndk = File(ndkHome.get())
                val observedNdkRevision = ndk.resolve("source.properties")
                    .takeIf { it.isFile }
                    ?.readLines()
                    ?.firstOrNull { it.trimStart().startsWith("Pkg.Revision") }
                    ?.substringAfter("=")
                    ?.trim()
                check(observedNdkRevision == pinnedAndroidNdkVersion) {
                    "Android NDK $pinnedAndroidNdkVersion is required, found ${observedNdkRevision ?: "<missing>"} at $ndk"
                }
                val toolchain = ndk.resolve("toolchains/llvm/prebuilt")
                    .listFiles()?.singleOrNull()
                    ?: error("Android NDK LLVM toolchain is unavailable under $ndk")
                val apiLevel = api.get()
                val output = layout.buildDirectory.file("generated/go-libs/$variant/$androidAbi/libdobby_vpn.so")
                    .get().asFile
                output.parentFile.mkdirs()
                val compiler = toolchain.resolve("bin/${triple}${apiLevel}-clang")
                val linker = toolchain.resolve("bin/${triple}${apiLevel}-clang++")
                check(compiler.isFile) { "Android NDK compiler is unavailable: $compiler" }
                check(linker.isFile) { "Android NDK C++ linker is unavailable: $linker" }

                // Keep Go/cgo's process-visible inputs identical across the two
                // reproducibility builds. In particular, do not let HOME, GOENV,
                // temporary directories, or inherited CGO flags affect the output.
                val reproducibleBuildRoot = goBuildRoot.get().asFile.resolve(variant)
                val goCache = reproducibleBuildRoot.resolve("cache")
                val goTemp = reproducibleBuildRoot.resolve("tmp")
                goCache.mkdirs()
                goTemp.mkdirs()
                val goBuild = mutableListOf(goBinary.get(), "build", "-buildmode=c-shared")
                val mod = prepareAndroidBridge(goBinary.get(), goModule,
                    reproducibleBuildRoot.resolve(androidAbi), toolchain, androidAbi)
                goBuild.add("-modfile=$mod")
                goBuild.add("-mod=readonly")
                goBuild.add("-tags=android,accessibility,static")
                goBuild.add("-trimpath")
                if (variant == "debug") {
                    goBuild.add("-gcflags=all=-N -l")
                }
                // The bridge arrives as a static archive, so Go does not infer
                // a C++ external linker from source files. Select the NDK C++
                // driver explicitly so -static-libstdc++ takes effect. Xray's
                // anet dependency updates Go's IPv6 interface cache on Android
                // and requires this linker option on Go 1.23+.
                // Both variants keep all symbol sections: the release APK gets
                // its debug content stripped explicitly from this output, so
                // the retained symbol file and the shipped lib share one link.
                goBuild.add(
                    "-ldflags=-buildid= -X core/buildinfo.Version=$releaseVersionName -X core/buildinfo.Commit=$sourceCommit -X core/buildinfo.Configuration=${if (variant == "debug") "Debug" else "Release"} -checklinkname=0 -extld=${linker.absolutePath} -extldflags=-static-libstdc++",
                )
                goBuild.addAll(listOf("-o", output.absolutePath, "./cmd/dobbyandroid"))
                commandLine(*goBuild.toTypedArray())
                workingDir(goModule)
                environment("GOOS", "android")
                environment("GOARCH", goArch)
                environment("CGO_ENABLED", "1")
                environment("CC", compiler.absolutePath)
                environment("GO111MODULE", "on")
                environment("GOENV", "off")
                environment("GOTOOLCHAIN", "local")
                environment("GOFLAGS", "-trimpath -buildvcs=false")
                environment("GOCACHE", goCache.absolutePath)
                environment("GOTMPDIR", goTemp.absolutePath)
                // Gradle inherits the caller's environment. Clear every
                // conventional C flag family so a buildserver image cannot
                // silently alter cgo's wrapper compilation or final link.
                environment("CGO_CFLAGS", if (variant == "debug") "-O0 -g" else "")
                environment("CGO_CPPFLAGS", "")
                environment("CGO_CXXFLAGS", if (variant == "debug") "-O0 -g" else "")
                // The shipped library must carry a build ID that survives
                // stripping; cgo passes this straight to the NDK linker.
                environment("CGO_LDFLAGS", "-Wl,--build-id=sha1")
                environment("CFLAGS", "")
                environment("CPPFLAGS", "")
                environment("CXXFLAGS", "")
                environment("LDFLAGS", "")
                environment("LANG", "C")
                environment("LC_ALL", "C")
                environment("TZ", "UTC")
                environment("SOURCE_DATE_EPOCH", "0")
            }
        }
    }
}

val ndkStripBinary = providers.provider {
    val ndk = File(ndkHome.get())
    ndk.resolve("toolchains/llvm/prebuilt")
        .listFiles()
        ?.singleOrNull()
        ?.resolve("bin/llvm-strip")
        ?.takeIf { it.isFile }
        ?: error("Android NDK llvm-strip is unavailable under $ndk")
}

val ndkReadelfBinary = providers.provider {
    val ndk = File(ndkHome.get())
    ndk.resolve("toolchains/llvm/prebuilt")
        .listFiles()
        ?.singleOrNull()
        ?.resolve("bin/llvm-readelf")
        ?.takeIf { it.isFile }
        ?: error("Android NDK llvm-readelf is unavailable under $ndk")
}

// Release ships stripped libs, but the unstripped link is what a symbol file
// must match. One link feeds both: strip copies into the packaged directory and
// keep the link output beside it.
val stripGoJniLibsRelease by tasks.registering {
    val sourceDirectory = layout.buildDirectory.dir("generated/go-libs/release")
    val strippedDirectory = layout.buildDirectory.dir("generated/go-libs-stripped/release")
    val symbolsDirectory = layout.buildDirectory.dir("generated/go-symbols/release")
    dependsOn(backendTasks.filter { it.name.startsWith("buildGoBackend_release_") })
    val symbolManifest = repoRoot.resolve(".github/scripts/release/symbol_manifest.py")
    inputs.file(symbolManifest).withPathSensitivity(PathSensitivity.RELATIVE)
    doLast {
        val strip = ndkStripBinary.get()
        val readelf = ndkReadelfBinary.get()
        val source = sourceDirectory.get().asFile
        val strippedRoot = strippedDirectory.get().asFile
        val symbolsRoot = symbolsDirectory.get().asFile
        val libs = source.walkTopDown().filter { it.isFile && it.name.endsWith(".so") }.toList()
        check(libs.isNotEmpty()) { "no release libs were built under $source" }
        libs.forEach { lib ->
            val relative = lib.relativeTo(source)
            val stripped = strippedRoot.resolve(relative)
            val symbols = symbolsRoot.resolve(relative)
            stripped.parentFile.mkdirs()
            symbols.parentFile.mkdirs()
            val stripProcess = ProcessBuilder(
                strip.absolutePath, "--strip-all", "-o", stripped.absolutePath, lib.absolutePath,
            ).redirectErrorStream(true).start()
            val stripOutput = stripProcess.inputStream.bufferedReader().readText()
            check(stripProcess.waitFor() == 0) {
                "${strip.name} failed for ${lib.name}: $stripOutput"
            }
            lib.copyTo(symbols, overwrite = true)
            // A linker ID can include discarded DWARF. Derive the paired ID
            // from the shipped content so F-Droid gets the same ELF bytes.
            val identityProcess = ProcessBuilder(
                "python3", symbolManifest.absolutePath, "normalize-android-build-id",
                "--stripped", stripped.absolutePath, "--symbols", symbols.absolutePath,
            ).inheritIO().start()
            check(identityProcess.waitFor() == 0) {
                "Android build ID normalization failed for ${lib.name}"
            }
            val kept = sections(readelf, symbols)
            val shipped = sections(readelf, stripped)
            val keptIds = buildId(readelf, symbols)
            val shippedIds = buildId(readelf, stripped)
            check(kept.contains(".debug_info") && kept.contains(".symtab")) {
                "retained lib ${lib.name} lost its debug sections"
            }
            check(!shipped.contains(".debug_info") && !shipped.contains(".symtab")) {
                "shipped lib ${lib.name} still carries debug sections"
            }
            check(keptIds.isNotEmpty() && keptIds == shippedIds) {
                "build identity differs between retained and shipped ${lib.name}"
            }
        }
    }
}

fun readelfOutput(readelf: File, vararg arguments: String): String {
    val process = ProcessBuilder(listOf(readelf.absolutePath, *arguments))
        .redirectErrorStream(true)
        .start()
    val output = process.inputStream.bufferedReader().readText()
    val status = process.waitFor()
    check(status == 0) { "${readelf.name} exited $status: $output" }
    return output
}

fun sections(readelf: File, lib: File): Set<String> {
    val pattern = Regex("""^\s*\[\s*\d+\]\s+(\S+)\s+""")
    return readelfOutput(readelf, "-S", "-W", lib.absolutePath)
        .lineSequence()
        .mapNotNull { line: String -> pattern.find(line)?.groupValues?.get(1) }
        .toSet()
}

fun buildId(readelf: File, lib: File): String {
    return Regex("""Build ID:\s*([0-9a-fA-F]+)""")
        .find(readelfOutput(readelf, "-n", lib.absolutePath))
        ?.groupValues
        ?.get(1)
        ?.lowercase()
        ?: ""
}

val goJniSources = listOf("release", "debug").associateWith { variant ->
    val taskSuffix = variant.replaceFirstChar { it.uppercase() }
    tasks.register<GeneratedSourceSync>("stageGoJniLibs$taskSuffix") {
        if (variant == "release") {
            dependsOn(stripGoJniLibsRelease)
            from(layout.buildDirectory.dir("generated/go-libs-stripped/release"))
        } else {
            dependsOn(backendTasks.filter { it.name.startsWith("buildGoBackend_${variant}_") })
            from(layout.buildDirectory.dir("generated/go-libs/$variant"))
        }
        include("**/*.so")
        generatedDirectory.set(layout.buildDirectory.dir("generated/android-jni-libs/$variant"))
    }
}

androidComponents.onVariants { variant ->
    val buildType = variant.buildType ?: error("Android variants must define a build type")
    variant.sources.assets?.addGeneratedSourceDirectory(copyLicenseAssets) {
        it.generatedDirectory
    }
    variant.sources.jniLibs?.addGeneratedSourceDirectory(
        goJniSources.getValue(buildType)
    ) {
        it.generatedDirectory
    }
    if (buildType == "debug") {
        variant.packaging.jniLibs.keepDebugSymbols.add("**/*.so")
    }
}

// The ABI builds share the Go cache and must run one at a time, including
// when Gradle is invoked with parallel execution enabled.
backendTasks.zipWithNext().forEach { (previous, current) ->
    current.configure { mustRunAfter(previous) }
}
tasks.configureEach {
    val variant = when (name) {
        "preReleaseBuild" -> "release"
        "preDebugBuild" -> "debug"
        else -> null
    }
    if (variant != null) {
        dependsOn(backendTasks.filter { it.name.startsWith("buildGoBackend_${variant}_") })
    }
}
tasks.named("preBuild") { dependsOn(copyLicenseAssets) }


dependencies {
    implementation(project(":presentation"))
    implementation("androidx.core:core-ktx:1.20.0")
    implementation("androidx.activity:activity-compose:1.10.1")
    implementation(platform("androidx.compose:compose-bom:2026.12.00"))
    implementation("androidx.compose.material3:material3")
    implementation("androidx.compose.ui:ui")
    implementation("androidx.compose.ui:ui-tooling-preview")
    debugImplementation("androidx.compose.ui:ui-tooling")
}
