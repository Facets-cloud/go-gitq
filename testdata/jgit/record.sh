#!/bin/sh
# Re-records ../exact-commits.json with real JGit. See README.md.
set -eu

JGIT=7.7.0.202606012155-r # the version the Facets control plane uses (v2/pom.xml)
GSON=2.13.1
SLF4J=2.0.18

here=$(cd "$(dirname "$0")" && pwd)
lib=${GITQ_JGIT_LIB:-${TMPDIR:-/tmp}/go-gitq-jgit-lib}
mkdir -p "$lib"

# fetch group/artifact version: the jar from Maven Central, checked against
# Maven Central's .sha1.
fetch() {
	jar=$2-$3.jar
	url=https://repo1.maven.org/maven2/$(echo "$1" | tr . /)/$2/$3/$jar
	if [ ! -f "$lib/$jar" ]; then
		curl -fsSL -o "$lib/$jar.tmp" "$url"
		want=$(curl -fsSL "$url.sha1" | cut -c1-40)
		got=$(shasum -a 1 "$lib/$jar.tmp" | cut -c1-40)
		[ "$want" = "$got" ] || { echo "sha1 mismatch for $jar" >&2; exit 1; }
		mv "$lib/$jar.tmp" "$lib/$jar"
	fi
	printf '%s' "$lib/$jar"
}

cp="$(fetch org.eclipse.jgit org.eclipse.jgit $JGIT):$(fetch com.google.code.gson gson $GSON):$(fetch org.slf4j slf4j-api $SLF4J)"
java=${JAVA_HOME:+$JAVA_HOME/bin/}java
"$java" -cp "$cp" "$here/RecordVectors.java" "$here/../exact-commits.json" "$JGIT"
