// qits-release: the Gradle init script of every release step
// (gradle -I "$QITS_GRADLE_INIT"), the counterpart of maven-settings.xml.
// Every read goes through the platform's addresses, in this order:
//
//   qits-maven   QITS_MAVEN_REPOSITORY_URL  the platform's own repository
//   qits-google  QITS_MAVEN_GOOGLE_URL      the platform's cache of maven.google.com
//   qits-central QITS_MAVEN_CENTRAL_URL     the platform's cache of Maven Central
//
// A variable that is unset or empty adds no repository. The runner puts its
// node mirror in all three, and the node mirror adds its own bearer, so a
// step reads with no credential. Where QITS_MAVEN_AUTH_USR and
// QITS_MAVEN_AUTH_PSW are both set (a build outside a step, against the
// platform's public names), each repository sends them, as the image
// builds' Maven does. AGP's plugin markers are on Google Maven and
// Kotlin's on Maven Central, so no Gradle Plugin Portal is needed; Gradle
// itself comes from the image, never services.gradle.org.
//
// Settings repositories (pluginManagement and dependencyResolutionManagement)
// are set before settings.gradle.kts runs. Any repository the settings
// script adds of its own (google(), mavenCentral(), gradlePluginPortal() of
// a generated project) is dropped once it has run, and
// RepositoriesMode.FAIL_ON_PROJECT_REPOS fails a project that declares
// repositories {} itself. A build script's buildscript {} classpath is not
// covered by that mode: it gets the same repositories added ahead of its
// own, and nothing more.

val qitsUser: String? = System.getenv("QITS_MAVEN_AUTH_USR")?.takeIf { it.isNotEmpty() }
val qitsPassword: String? = System.getenv("QITS_MAVEN_AUTH_PSW")?.takeIf { it.isNotEmpty() }
val qitsRepositories: List<Pair<String, String>> = listOf(
    "qits-maven" to "QITS_MAVEN_REPOSITORY_URL",
    "qits-google" to "QITS_MAVEN_GOOGLE_URL",
    "qits-central" to "QITS_MAVEN_CENTRAL_URL",
).mapNotNull { (name, variable) -> System.getenv(variable)?.takeIf { it.isNotEmpty() }?.let { name to it } }
val qitsNames: Set<String> = qitsRepositories.map { it.first }.toSet()

fun RepositoryHandler.qits() {
    for ((repository, address) in qitsRepositories) {
        maven {
            name = repository
            url = uri(address)
            // The node mirror is plain http on the node's own address.
            isAllowInsecureProtocol = address.startsWith("http://")
            if (qitsUser != null && qitsPassword != null) {
                credentials {
                    username = qitsUser
                    password = qitsPassword
                }
            }
        }
    }
}

fun RepositoryHandler.onlyQits() {
    val foreign = filter { it.name !in qitsNames }
    if (foreign.isNotEmpty()) {
        logger.info("qits-release: reading through the platform instead of ${foreign.joinToString { it.name }}")
        removeAll(foreign)
    }
}

beforeSettings {
    pluginManagement.repositories.clear()
    pluginManagement.repositories.qits()
    dependencyResolutionManagement.repositories.clear()
    dependencyResolutionManagement.repositories.qits()
    dependencyResolutionManagement.repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
}

settingsEvaluated {
    pluginManagement.repositories.onlyQits()
    dependencyResolutionManagement.repositories.onlyQits()
    dependencyResolutionManagement.repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
}

beforeProject {
    buildscript.repositories.qits()
}
