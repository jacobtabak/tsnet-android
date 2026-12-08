pluginManagement {
    repositories {
        google()
        mavenCentral()
        gradlePluginPortal()
    }
}

dependencyResolutionManagement {
    repositoriesMode = RepositoriesMode.FAIL_ON_PROJECT_REPOS
    repositories {
        google()
        mavenCentral()
        // Go, which the build downloads to run gomobile (go1.27.4.linux-amd64.tar.gz…).
        ivy("https://go.dev/dl") {
            patternLayout { artifact("[artifact][revision].[classifier].[ext]") }
            metadataSources { artifact() }
            content { includeModule("dev.golang", "go") }
        }
    }
}

rootProject.name = "tsnet-android"

include(":tsnet")
