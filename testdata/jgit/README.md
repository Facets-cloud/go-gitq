# Recording the exact-commit vectors with JGit

`../exact-commits.json` holds the commits JGit makes for each case. Every case
is recorded by `RecordVectors.java` with real JGit, the version the Facets
control plane uses (`7.7.0.202606012155-r`): an in-memory repository, the
seed commit from the file's `seed`, and for each case the control plane's
`GitService.commitFileChanges` (DirCache edits, then `CommitBuilder`) with
`new PersonIdent(name, email, Date, TimeZone)` for author and committer.

To re-record (needs `curl` and a JDK 17; the jars come from Maven Central and
are checked against its `.sha1` files):

```
JAVA_HOME=$(brew --prefix openjdk@17)/libexec/openjdk.jdk/Contents/Home testdata/jgit/record.sh
```

Run it from anywhere; it rewrites `testdata/exact-commits.json` in place and
prints, per case, whether the commit changed. Only `commit`, `tree`,
`object` and `source` are written; a case's inputs (`files`, `message`,
`author`, `time`, `zone`) are never changed. To add a case, append its inputs
to `cases` (any `commit`) and run the script.

The jars are cached in `$TMPDIR/go-gitq-jgit-lib` (`GITQ_JGIT_LIB` overrides).
If a recorded commit changes, go-gitq disagrees with JGit: fix go-gitq, not
the data.
