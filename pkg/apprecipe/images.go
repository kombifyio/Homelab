package apprecipe

import (
	"slices"
	"strconv"
	"strings"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"

	"github.com/kombifyio/homelab/pkg/appcatalog"
)

// backingImage is a published image that serves other containers, not a
// person. storage are the folders the image itself declares as volumes, read
// from the published image configurations on 2026-12-30: StackKits refuses a
// container whose document does not keep exactly those.
type backingImage struct {
	storage func(tag string) []string
}

func keeps(folders ...string) func(string) []string {
	return func(string) []string { return folders }
}

// backingImages is keyed by the last part of the image name, so a mirror or a
// variant such as pgvector/pgvector is found under its own line.
var backingImages = map[string]backingImage{
	"postgres": {postgresStorage}, "postgresql": {}, "pgvector": {postgresStorage}, "postgis": {postgresStorage},
	"mariadb": {keeps("/var/lib/mysql")}, "mysql": {keeps("/var/lib/mysql")}, "mongo": {keeps("/data/configdb", "/data/db")}, "mongodb": {},
	"redis": {redisStorage}, "valkey": {}, "keydb": {keeps("/data")}, "dragonfly": {}, "memcached": {},
	"rabbitmq": {keeps("/var/lib/rabbitmq")}, "nats": {}, "kafka": {}, "zookeeper": {}, "etcd": {},
	"clickhouse-server": {keeps("/var/lib/clickhouse")}, "elasticsearch": {}, "opensearch": {}, "couchdb": {keeps("/opt/couchdb/data")},
	"influxdb": {}, "cassandra": {}, "meilisearch": {}, "typesense": {}, "qdrant": {}, "weaviate": {}, "chroma": {},
	"tika": {}, "gotenberg": {}, "pgbouncer": {}, "browserless": {}, "chrome": {}, "playwright": {}, "libretranslate": {},
}

// postgresStorage: PostgreSQL 18 moved its folder one level up.
func postgresStorage(tag string) []string {
	major, _, _ := strings.Cut(strings.TrimPrefix(tag, "pg"), ".")
	major, _, _ = strings.Cut(major, "-")
	version, err := strconv.Atoi(major)
	if err != nil {
		return nil // a moving tag: the review reads the image
	}
	if version >= 18 {
		return []string{"/var/lib/postgresql"}
	}
	return []string{"/var/lib/postgresql/data"}
}

// redisStorage: Redis 8 declares no volume any more.
func redisStorage(tag string) []string {
	major, _, _ := strings.Cut(tag, ".")
	major, _, _ = strings.Cut(major, "-")
	if version, err := strconv.Atoi(major); err != nil || version >= 8 {
		return nil
	}
	return []string{"/data"}
}

func backing(image string) (backingImage, bool) {
	repo := appcatalog.ParseImage(image).Repo
	found, ok := backingImages[repo[strings.LastIndex(repo, "/")+1:]]
	return found, ok
}

// ownCommands are the commands an image runs anyway. A source that repeats one
// changes nothing.
var ownCommands = map[string][]string{
	"redis": {"redis-server"}, "valkey": {"valkey-server"}, "postgres": {"postgres"}, "mongo": {"mongod"},
	"mariadb": {"mariadbd", "mysqld"}, "mysql": {"mysqld"}, "memcached": {"memcached"},
}

func defaultCommand(service *composeService) bool {
	repo := appcatalog.ParseImage(service.image).Repo
	return len(service.command) == 1 && slices.Contains(ownCommands[repo[strings.LastIndex(repo, "/")+1:]], service.command[0])
}

// publicImage writes an image as the document contract names it: registry
// host, repository and a tag or digest.
func publicImage(reference string) (image string, moving, ok bool) {
	reference = strings.TrimSpace(reference)
	if name, digest, pinned := strings.Cut(reference, "@"); pinned {
		if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
			name = name[:colon]
		}
		reference = name + "@" + digest
	} else if strings.LastIndex(reference, ":") <= strings.LastIndex(reference, "/") {
		reference += ":latest"
	}
	host, _, nested := strings.Cut(reference, "/")
	switch {
	case !nested:
		reference = "docker.io/library/" + reference
	case !strings.ContainsAny(host, ".:"):
		if host == "localhost" {
			return "", false, false
		}
		reference = "docker.io/" + reference
	case !strings.Contains(strings.Split(host, ":")[0], "."):
		return "", false, false // a registry without a public name
	}
	if _, _, err := contract.SplitImage(reference); err != nil {
		return "", false, false
	}
	_, tag, _ := strings.Cut(reference[strings.LastIndex(reference, "/")+1:], ":")
	return reference, !strings.Contains(reference, "@") && !strings.ContainsAny(tag, "0123456789"), true
}

// knownWebPorts are the web ports the application catalog knows for an image.
func knownWebPorts(image string) []int {
	return appcatalog.Match(appcatalog.Subject{Image: image}).WebPorts()
}
