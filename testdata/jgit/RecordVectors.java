// RecordVectors re-records testdata/exact-commits.json with real JGit.
//
// For every case it applies the case's files on top of the seed commit the
// way the Facets control plane does (GitService.commitFileChanges: DirCache
// edits, a write always applied, a delete only if DirCache has that path, no
// commit when nothing applied), with PersonIdent(name, email, Date, TimeZone)
// as author and committer and CommitBuilder for the commit. It then writes
// back each case's commit id, tree id and raw commit object, and marks the
// case "source": "jgit". Inputs (files, message, author, time, zone) are read
// from the file and never changed. Nothing touches disk but the JSON file:
// the repository is in memory.
//
// See README.md in this directory for the command.
import com.google.gson.Gson;
import com.google.gson.GsonBuilder;
import com.google.gson.JsonArray;
import com.google.gson.JsonElement;
import com.google.gson.JsonObject;
import com.google.gson.JsonParser;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Date;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Objects;
import java.util.TimeZone;
import org.eclipse.jgit.dircache.DirCache;
import org.eclipse.jgit.dircache.DirCacheBuilder;
import org.eclipse.jgit.dircache.DirCacheEditor;
import org.eclipse.jgit.dircache.DirCacheEntry;
import org.eclipse.jgit.internal.storage.dfs.DfsRepositoryDescription;
import org.eclipse.jgit.internal.storage.dfs.InMemoryRepository;
import org.eclipse.jgit.lib.CommitBuilder;
import org.eclipse.jgit.lib.Constants;
import org.eclipse.jgit.lib.FileMode;
import org.eclipse.jgit.lib.ObjectId;
import org.eclipse.jgit.lib.ObjectInserter;
import org.eclipse.jgit.lib.ObjectReader;
import org.eclipse.jgit.lib.PersonIdent;
import org.eclipse.jgit.revwalk.RevCommit;
import org.eclipse.jgit.revwalk.RevWalk;
import org.eclipse.jgit.util.RawParseUtils;

public class RecordVectors {
  public static void main(String[] args) throws Exception {
    if (args.length != 2) {
      System.err.println("usage: RecordVectors <exact-commits.json> <jgit version>");
      System.exit(2);
    }
    Path file = Path.of(args[0]);
    JsonObject root = JsonParser.parseString(Files.readString(file)).getAsJsonObject();
    InMemoryRepository repo = new InMemoryRepository(new DfsRepositoryDescription("vectors"));

    ObjectId seed = writeSeed(repo, root.getAsJsonObject("seed"));
    String wantSeed = root.getAsJsonObject("seed").get("commit").getAsString();
    if (!seed.getName().equals(wantSeed)) {
      throw new IllegalStateException("seed commit " + seed.getName() + ", file says " + wantSeed);
    }

    int changed = 0;
    for (JsonElement e : root.getAsJsonArray("cases")) {
      JsonObject c = e.getAsJsonObject();
      String name = c.get("name").getAsString();
      Map<String, byte[]> changes = new LinkedHashMap<>();
      if (c.has("files") && !c.get("files").isJsonNull()) {
        for (JsonElement fe : c.getAsJsonArray("files")) {
          JsonObject f = fe.getAsJsonObject();
          JsonElement content = f.get("content");
          changes.put(
              f.get("path").getAsString(),
              content == null || content.isJsonNull()
                  ? null
                  : content.getAsString().getBytes(StandardCharsets.UTF_8));
        }
      }
      JsonObject author = c.getAsJsonObject("author");
      PersonIdent ident =
          new PersonIdent(
              author.get("name").getAsString(),
              author.get("email").getAsString(),
              new Date(c.get("time").getAsLong() * 1000),
              timeZone(c.get("zone").getAsString()));
      String[] got = commitFileChanges(repo, seed, changes, c.get("message").getAsString(), ident);

      String[] old = {str(c, "commit"), str(c, "tree"), str(c, "object")};
      String oldSource = str(c, "source");
      if (!Objects.equals(old[0], got[0])
          || !Objects.equals(old[1], got[1])
          || !Objects.equals(old[2], got[2])) {
        changed++;
        System.out.printf(
            "%-40s %s (source %s): commit %s -> %s%n", name, "CHANGED", oldSource, old[0], got[0]);
      } else {
        System.out.printf("%-40s same (source %s)%n", name, oldSource);
      }
      c.addProperty("source", "jgit");
      c.addProperty("commit", got[0]);
      c.remove("tree");
      c.remove("object");
      if (got[1] != null) {
        c.addProperty("tree", got[1]);
        c.addProperty("object", got[2]);
      }
    }
    root.addProperty(
        "comment",
        "Commits JGit "
            + args[1]
            + " made on top of seed, recorded with testdata/jgit/RecordVectors.java"
            + " (source jgit; see testdata/jgit/README.md). A case with commit \"\" made no"
            + " commit. zone is an IANA name or a fixed ±hhmm offset.");
    Gson gson = new GsonBuilder().setPrettyPrinting().disableHtmlEscaping().serializeNulls().create();
    Files.writeString(file, gson.toJson(root) + "\n");
    System.out.printf("%d cases, %d changed%n", root.getAsJsonArray("cases").size(), changed);
  }

  static String str(JsonObject o, String k) {
    JsonElement e = o.get(k);
    return e == null || e.isJsonNull() ? null : e.getAsString();
  }

  /** IANA name, or a fixed offset written ±hhmm. */
  static TimeZone timeZone(String z) {
    if (z.startsWith("+") || z.startsWith("-")) {
      return TimeZone.getTimeZone("GMT" + z.substring(0, 3) + ":" + z.substring(3));
    }
    TimeZone tz = TimeZone.getTimeZone(z);
    if (!tz.getID().equals(z)) {
      throw new IllegalArgumentException("unknown zone " + z);
    }
    return tz;
  }

  /** The seed commit: its files, ident and message as the file gives them. */
  static ObjectId writeSeed(InMemoryRepository repo, JsonObject seed) throws IOException {
    try (ObjectInserter ins = repo.newObjectInserter()) {
      DirCache index = DirCache.newInCore();
      DirCacheEditor editor = index.editor();
      for (JsonElement fe : seed.getAsJsonArray("files")) {
        JsonObject f = fe.getAsJsonObject();
        ObjectId blob =
            ins.insert(
                Constants.OBJ_BLOB,
                f.get("content").getAsString().getBytes(StandardCharsets.UTF_8));
        boolean exec = f.has("executable") && f.get("executable").getAsBoolean();
        editor.add(
            new DirCacheEditor.PathEdit(f.get("path").getAsString()) {
              @Override
              public void apply(DirCacheEntry entry) {
                entry.setFileMode(exec ? FileMode.EXECUTABLE_FILE : FileMode.REGULAR_FILE);
                entry.setObjectId(blob);
              }
            });
      }
      editor.finish();
      PersonIdent ident =
          RawParseUtils.parsePersonIdent(
              seed.get("author").getAsString() + " " + seed.get("time").getAsString());
      CommitBuilder commit = new CommitBuilder();
      commit.setTreeId(index.writeTree(ins));
      commit.setAuthor(ident);
      commit.setCommitter(ident);
      commit.setMessage(seed.get("message").getAsString());
      ObjectId id = ins.insert(commit);
      ins.flush();
      return id;
    }
  }

  /**
   * GitService.commitFileChanges from the Facets control plane, minus the ref update: changes
   * applied on top of base. Returns {commit, tree, raw commit object}, or {"", null, null} when no
   * change applied (no commit).
   */
  static String[] commitFileChanges(
      InMemoryRepository repository,
      ObjectId baseId,
      Map<String, byte[]> changes,
      String commitMsg,
      PersonIdent ident)
      throws IOException {
    try (RevWalk revWalk = new RevWalk(repository);
        ObjectInserter inserter = repository.newObjectInserter();
        ObjectReader reader = repository.newObjectReader()) {
      RevCommit base = revWalk.parseCommit(baseId);
      DirCache index = DirCache.newInCore();
      DirCacheBuilder builder = index.builder();
      builder.addTree(new byte[0], DirCacheEntry.STAGE_0, reader, base.getTree());
      builder.finish();

      DirCacheEditor editor = index.editor();
      int applied = 0;
      for (Map.Entry<String, byte[]> change : changes.entrySet()) {
        String path = change.getKey();
        if (change.getValue() == null) {
          if (index.findEntry(path) >= 0) {
            editor.add(new DirCacheEditor.DeletePath(path));
            applied++;
          }
        } else {
          ObjectId blob = inserter.insert(Constants.OBJ_BLOB, change.getValue());
          editor.add(
              new DirCacheEditor.PathEdit(path) {
                @Override
                public void apply(DirCacheEntry entry) {
                  // A new path has no mode yet; an existing one keeps its mode.
                  if (entry.getRawMode() == 0) {
                    entry.setFileMode(FileMode.REGULAR_FILE);
                  }
                  entry.setObjectId(blob);
                }
              });
          applied++;
        }
      }
      if (applied == 0) {
        return new String[] {"", null, null};
      }
      editor.finish();

      CommitBuilder commit = new CommitBuilder();
      ObjectId tree = index.writeTree(inserter);
      commit.setTreeId(tree);
      commit.setParentId(base);
      commit.setAuthor(ident);
      commit.setCommitter(ident);
      commit.setMessage(commitMsg);
      byte[] raw = commit.build();
      ObjectId commitId = inserter.insert(commit);
      inserter.flush();
      if (!commitId.equals(new ObjectInserter.Formatter().idFor(Constants.OBJ_COMMIT, raw))) {
        throw new IllegalStateException("commit id does not hash its bytes");
      }
      return new String[] {
        commitId.getName(), tree.getName(), new String(raw, StandardCharsets.UTF_8)
      };
    }
  }
}
