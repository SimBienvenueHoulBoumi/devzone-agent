package bootstrap

// ReleaseConfigMap : versions que l'installeur fait connaître à la console, dans son namespace.
const ReleaseConfigMap = "devzone-release"

// Release : versions éprouvées ensemble par cette version de devzone-agent. La console les lit dans le fichier
// devzone-release.json de la dernière release, ou dans ReleaseConfigMap ; les clés sont celles qu'elle attend.
func Release(agent string) map[string]string {
	return map[string]string{"agent": agent, "sentinel": ConsoleVersion("sentinel"), "web": ConsoleVersion("sentinel-web")}
}
