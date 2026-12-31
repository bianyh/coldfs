-- A transaction contains the namespace, block mappings, reference counts AND
-- payloads. No second journal or external chunk directory to reconcile.
PRAGMA application_id = 0x43465332;
PRAGMA user_version = 2;

CREATE TABLE nodes (
  ino INTEGER PRIMARY KEY AUTOINCREMENT,
  mode INTEGER NOT NULL,
  size INTEGER NOT NULL DEFAULT 0 CHECK(size>=0),
  allocated INTEGER NOT NULL DEFAULT 0 CHECK(allocated>=0),
  links INTEGER NOT NULL DEFAULT 0 CHECK(links>=0),
  subdirs INTEGER NOT NULL DEFAULT 0 CHECK(subdirs>=0),
  atime INTEGER NOT NULL, mtime INTEGER NOT NULL, ctime INTEGER NOT NULL,
  last_use INTEGER NOT NULL,
  hits INTEGER NOT NULL DEFAULT 0,
  target BLOB,
  generation INTEGER NOT NULL DEFAULT 0,
  CHECK ((mode & 61440) IN (32768,16384,40960)),
  CHECK (((mode & 61440)=40960) = (target IS NOT NULL))
) STRICT;
CREATE INDEX orphans ON nodes(ino) WHERE links=0;

-- The row id is also a stable, monotonic readdir cookie. Names are bytes:
-- Linux filenames need not be UTF-8.
CREATE TABLE entries (
  cookie INTEGER PRIMARY KEY AUTOINCREMENT,
  parent INTEGER NOT NULL REFERENCES nodes,
  name BLOB NOT NULL CHECK(length(name) BETWEEN 1 AND 255),
  child INTEGER NOT NULL REFERENCES nodes,
  UNIQUE(parent,name)
) STRICT;
CREATE INDEX backlinks ON entries(child);
CREATE INDEX directory_stream ON entries(parent,cookie);
CREATE TRIGGER link AFTER INSERT ON entries BEGIN
  UPDATE nodes SET links=links+1 WHERE ino=new.child;
  UPDATE nodes SET subdirs=subdirs+1 WHERE ino=new.parent
    AND (SELECT mode & 61440 FROM nodes WHERE ino=new.child)=16384;
END;
CREATE TRIGGER unlink AFTER DELETE ON entries BEGIN
  UPDATE nodes SET links=links-1 WHERE ino=old.child;
  UPDATE nodes SET subdirs=subdirs-1 WHERE ino=old.parent
    AND (SELECT mode & 61440 FROM nodes WHERE ino=old.child)=16384;
END;
CREATE TABLE xattrs (
  ino INTEGER NOT NULL REFERENCES nodes ON DELETE CASCADE,
  name TEXT NOT NULL, value BLOB NOT NULL,
  PRIMARY KEY(ino,name)
) WITHOUT ROWID, STRICT;

-- Hash and raw_size identify immutable, nonzero uncompressed bytes. The
-- representation can change in a transaction without changing any inode.
CREATE TABLE objects (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  digest BLOB NOT NULL UNIQUE CHECK(length(digest)=32),
  raw_size INTEGER NOT NULL CHECK(raw_size BETWEEN 1 AND 131072),
  codec INTEGER NOT NULL CHECK(codec BETWEEN 0 AND 19),
  attempted INTEGER NOT NULL DEFAULT 0,
  refs INTEGER NOT NULL DEFAULT 0 CHECK(refs>=0),
  payload BLOB NOT NULL CHECK(length(payload) BETWEEN 1 AND 131072)
) STRICT;
CREATE TABLE blocks (
  ino INTEGER NOT NULL REFERENCES nodes ON DELETE CASCADE,
  idx INTEGER NOT NULL CHECK(idx>=0),
  object INTEGER NOT NULL REFERENCES objects,
  PRIMARY KEY(ino, idx)
) WITHOUT ROWID, STRICT;
CREATE INDEX sharing ON blocks(object,ino);
CREATE TRIGGER addref AFTER INSERT ON blocks BEGIN
  UPDATE nodes SET allocated=allocated+(SELECT length(payload) FROM objects WHERE id=new.object) WHERE ino=new.ino;
  UPDATE objects SET refs=refs+1 WHERE id=new.object;
END;
CREATE TRIGGER release AFTER DELETE ON blocks BEGIN
  UPDATE nodes SET allocated=allocated-(SELECT length(payload) FROM objects WHERE id=old.object) WHERE ino=old.ino;
  UPDATE objects SET refs=refs-1 WHERE id=old.object;
  DELETE FROM objects WHERE id=old.object AND refs=0;
END;
CREATE TABLE state (name TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT;

CREATE TRIGGER resize AFTER UPDATE OF payload ON objects
WHEN length(new.payload)<>length(old.payload) BEGIN
  UPDATE nodes SET allocated=allocated+(length(new.payload)-length(old.payload))*
    (SELECT count(*) FROM blocks WHERE object=new.id AND ino=nodes.ino)
  WHERE ino IN (SELECT ino FROM blocks WHERE object=new.id);
END;

-- Only populated while a resumable offline import is in progress.
CREATE TABLE staging (
  ino INTEGER PRIMARY KEY REFERENCES nodes ON DELETE CASCADE,
  source TEXT NOT NULL UNIQUE,
  stamp TEXT NOT NULL,
  complete INTEGER NOT NULL DEFAULT 0
) STRICT;

-- Keep routine status polling off the object B-tree. The counters are
-- derived (check recomputes them) and change in the same commit as each
-- payload. Older v2 stores without this optimization use an aggregate query.
CREATE TABLE totals (
  singleton INTEGER PRIMARY KEY CHECK(singleton=1),
  objects INTEGER NOT NULL, refs INTEGER NOT NULL,
  compressed INTEGER NOT NULL, logical INTEGER NOT NULL,
  raw INTEGER NOT NULL, stored INTEGER NOT NULL
) STRICT;
INSERT INTO totals VALUES (1,0,0,0,0,0,0);
CREATE TRIGGER count_insert AFTER INSERT ON objects BEGIN
  UPDATE totals SET objects=objects+1, refs=refs+new.refs,
    compressed=compressed+(new.codec>0), logical=logical+new.refs*new.raw_size,
    raw=raw+new.raw_size, stored=stored+length(new.payload);
END;
CREATE TRIGGER count_delete AFTER DELETE ON objects BEGIN
  UPDATE totals SET objects=objects-1, refs=refs-old.refs,
    compressed=compressed-(old.codec>0), logical=logical-old.refs*old.raw_size,
    raw=raw-old.raw_size, stored=stored-length(old.payload);
END;
CREATE TRIGGER count_update AFTER UPDATE OF refs,payload,codec ON objects BEGIN
  UPDATE totals SET refs=refs+new.refs-old.refs,
    compressed=compressed+(new.codec>0)-(old.codec>0),
    logical=logical+(new.refs-old.refs)*new.raw_size,
    stored=stored+length(new.payload)-length(old.payload);
END;
