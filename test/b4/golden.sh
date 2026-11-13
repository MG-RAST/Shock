#!/bin/bash
# Golden dataset for the mgo -> MongoDB Go driver migration (see shock-server/integration/b4_golden_test.go).
#
#   golden.sh generate   build the dataset through the API of a running server (old code, MongoDB 5.0), then
#                        mongodump the database and tar the data directory, while the data is still there
#   golden.sh restore    mongorestore the dump and unpack the data directory (into an empty mongod / data dir)
#   golden.sh compare    re-fetch everything through the API of a running server (new code) and compare it
#                        with what generate recorded; exits non-zero and lists every difference otherwise
#
# Output directory (GOLDEN_DIR) after generate:
#   api/            manifest.json, nodes/, acl/, access/, downloads/, queries/  (what the API returned)
#   dump/<db>/      mongodump output
#   data.tar.gz     the server's data directory (paths.data), incl. the <id>.bson files that --reload reads
#   info.txt        db name, data path, hosts, mongod / mongodump versions, git revision
#   shock.conf.orig the server config that was used
#
# Environment:
#   GOLDEN_DIR           output / input directory (required)
#   SHOCK_SERVER_URL     base URL of the running server, e.g. http://127.0.0.1:7550 (required)
#   SHOCK_CONFIG         config file of the running server (required): hosts, database and paths.data are read
#                        from it; the tests read the mongo hosts from it too
#   GOLDEN_MONGO_IMAGE   image providing mongodump/mongorestore/mongosh   (default docker://mongo:5.0)
#   GOLDEN_MONGO_ARGS    extra arguments for mongodump/mongorestore, e.g. "--username u --password p
#                        --authenticationDatabase admin"
#   GOLDEN_TEST_BIN      prebuilt test binary (go test -c ./shock-server/integration/); if unset, `go test` is run
#   GOLDEN_GO_TEST       command used instead of plain `go test -mod=vendor -count=1 -v` (e.g. a wrapper script)
#   SHOCK_GOLDEN_SKIP_PREAUTH=1   compare: skip the preauth download (a preauth is single use, so a second compare
#                                 on the same data needs this)
#
# Things to know:
#  * generate must run the dump from inside the test run (SHOCK_GOLDEN_HOOK), because TestMain in
#    helpers_test.go drops the whole database when the test binary exits.
#  * TestMain creates test_user1/test_user2 with user.New on every run. On a database that already contains them
#    (any restored one) that fails on the unique Users.username index and the test binary exits before running
#    anything. `compare` therefore points the test binary at a throw-away decoy database (same mongod, other
#    database name) through SHOCK_CONFIG; the server under test keeps using the restored database, and the
#    restored Users collection supplies the users and passwords. The decoy database is dropped by TestMain.
#  * Nodes created by copy_data / subset store the absolute path of the parent's data file in the database, so the
#    data directory must be restored to the same absolute path (restore refuses otherwise).
#  * The server must be started on the restored data after `restore`; `restore` does not start anything.
#
# Typical use:
#   old server + MongoDB 5.0 running:  GOLDEN_DIR=/x/golden SHOCK_SERVER_URL=... SHOCK_CONFIG=... golden.sh generate
#   stop; start a fresh mongod (any version) and an empty data dir:  ... golden.sh restore
#   start the new server on that mongod and data dir:                ... golden.sh compare

set -euo pipefail

SELF=$(readlink -f "${BASH_SOURCE[0]}")
REPO=$(cd "$(dirname "$SELF")/../.." && pwd)
MONGO_IMAGE=${GOLDEN_MONGO_IMAGE:-docker://mongo:5.0}
read -r -a MONGO_ARGS <<<"${GOLDEN_MONGO_ARGS:-}"

die() { echo "golden.sh: $*" >&2; exit 1; }

need() {
	local v
	for v in "$@"; do [ -n "${!v:-}" ] || die "$v is required (see the header of $SELF)"; done
}

ini_get() { # file section key
	awk -F= -v sec="[$2]" -v key="$3" '
		/^[[:space:]]*\[/ { line = $0; gsub(/^[[:space:]]+|[[:space:]]+$/, "", line); ins = (line == sec); next }
		ins { k = $1; gsub(/[[:space:]]/, "", k); if (k == key) { sub(/^[^=]*=/, ""); gsub(/^[[:space:]]+|[[:space:]]+$/, ""); print; exit } }
	' "$1"
}

setup() {
	need GOLDEN_DIR SHOCK_SERVER_URL SHOCK_CONFIG
	GOLDEN_DIR=$(realpath -m "$GOLDEN_DIR")
	SHOCK_CONFIG=$(realpath "$SHOCK_CONFIG")
	MONGO_HOSTS=$(ini_get "$SHOCK_CONFIG" Mongodb hosts)
	MONGO_DB=$(ini_get "$SHOCK_CONFIG" Mongodb database)
	DATA_DIR=$(ini_get "$SHOCK_CONFIG" Paths data)
	[ -n "$MONGO_HOSTS" ] && [ -n "$MONGO_DB" ] && [ -n "$DATA_DIR" ] || die "cannot read [Mongodb] hosts/database and [Paths] data from $SHOCK_CONFIG"
	export SHOCK_SERVER_URL SHOCK_CONFIG
}

mongo_tool() { # tool args... ; the tool sees GOLDEN_DIR
	local tool=$1; shift
	apptainer -s exec -B "$GOLDEN_DIR" "$MONGO_IMAGE" "$tool" "$@"
}

run_tests() { # regex
	local regex=$1
	if [ -n "${GOLDEN_TEST_BIN:-}" ]; then
		"$GOLDEN_TEST_BIN" -test.count=1 -test.v -test.run "$regex"
	else
		cd "$REPO"
		# shellcheck disable=SC2086
		${GOLDEN_GO_TEST:-go test -mod=vendor -count=1 -v} -run "$regex" ./shock-server/integration/
	fi
}

cmd_generate() {
	setup
	[ ! -e "$GOLDEN_DIR/api/manifest.json" ] || die "$GOLDEN_DIR/api/manifest.json exists, use a new GOLDEN_DIR"
	mkdir -p "$GOLDEN_DIR"
	export SHOCK_GOLDEN_OUT="$GOLDEN_DIR/api"
	SHOCK_GOLDEN_HOOK="$(printf %q "$SELF") _dump"
	export SHOCK_GOLDEN_HOOK
	export GOLDEN_DIR
	run_tests '^TestB4GoldenGenerate$'
	[ -s "$GOLDEN_DIR/data.tar.gz" ] && [ -d "$GOLDEN_DIR/dump/$MONGO_DB" ] || die "dump step did not produce data.tar.gz and dump/$MONGO_DB"
	echo "golden dataset written to $GOLDEN_DIR"
}

# invoked by the generator test through SHOCK_GOLDEN_HOOK
cmd_dump() {
	setup
	echo "golden.sh: dumping database $MONGO_DB from $MONGO_HOSTS"
	rm -rf "$GOLDEN_DIR/dump"
	mongo_tool mongodump --host "$MONGO_HOSTS" --db "$MONGO_DB" "${MONGO_ARGS[@]}" --out "$GOLDEN_DIR/dump"
	echo "golden.sh: archiving data directory $DATA_DIR"
	tar -C "$DATA_DIR" -czf "$GOLDEN_DIR/data.tar.gz" .
	cp "$SHOCK_CONFIG" "$GOLDEN_DIR/shock.conf.orig"
	{
		echo "db=$MONGO_DB"
		echo "data_path=$DATA_DIR"
		echo "hosts=$MONGO_HOSTS"
		echo "date=$(date -u +%FT%TZ)"
		echo "git=$(git -C "$REPO" rev-parse HEAD 2>/dev/null || echo unknown)"
		echo "mongodump=$(mongo_tool mongodump --version 2>&1 | head -1)"
		echo "mongod=$(mongo_tool mongosh --quiet --host "$MONGO_HOSTS" "${MONGO_ARGS[@]}" --eval 'db.version()' 2>/dev/null || echo unknown)"
	} >"$GOLDEN_DIR/info.txt"
	echo "golden.sh: dump done"
}

cmd_restore() {
	setup
	[ -f "$GOLDEN_DIR/info.txt" ] || die "$GOLDEN_DIR/info.txt missing, not a golden directory"
	local src_db src_data
	src_db=$(sed -n 's/^db=//p' "$GOLDEN_DIR/info.txt")
	src_data=$(sed -n 's/^data_path=//p' "$GOLDEN_DIR/info.txt")
	[ "$src_data" = "$DATA_DIR" ] || die "data path differs: dump was taken with $src_data, config says $DATA_DIR (copied nodes store absolute file paths)"
	if [ -d "$DATA_DIR" ] && [ -n "$(ls -A "$DATA_DIR")" ]; then die "$DATA_DIR is not empty"; fi
	mkdir -p "$DATA_DIR"
	tar -C "$DATA_DIR" -xzf "$GOLDEN_DIR/data.tar.gz"
	mongo_tool mongorestore --host "$MONGO_HOSTS" "${MONGO_ARGS[@]}" --drop \
		--nsInclude "$src_db.*" --nsFrom "$src_db.*" --nsTo "$MONGO_DB.*" --dir "$GOLDEN_DIR/dump"
	echo "restored $src_db into $MONGO_DB at $MONGO_HOSTS, data into $DATA_DIR"
}

cmd_compare() {
	setup
	[ -f "$GOLDEN_DIR/api/manifest.json" ] || die "$GOLDEN_DIR/api/manifest.json missing"
	# Basic auth rejects empty passwords; give the admin of the old dataset the
	# password the test harness uses (TestMain seeds only its decoy database).
	mongo_tool mongosh --quiet --host "$MONGO_HOSTS" "${MONGO_ARGS[@]}" "$MONGO_DB" --eval \
		'db.Users.updateOne({username: "test_admin", password: ""}, {$set: {password: "password-admin"}})' >/dev/null
	local decoy
	decoy=$(mktemp "${TMPDIR:-/tmp}/golden-decoy-XXXXXX.conf")
	trap "rm -f '$decoy'" EXIT
	sed -e "s#^database=.*#database=${MONGO_DB}_golden_decoy#" "$SHOCK_CONFIG" >"$decoy"
	export SHOCK_CONFIG="$decoy"
	export SHOCK_GOLDEN_IN="$GOLDEN_DIR/api"
	run_tests '^TestB4GoldenCompare$'
}

case "${1:-}" in
generate) cmd_generate ;;
_dump) cmd_dump ;;
restore) cmd_restore ;;
compare) cmd_compare ;;
*) sed -n '2,/^$/p' "$SELF" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
