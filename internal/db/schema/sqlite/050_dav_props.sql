-- Properties that WebDAV clients set with PROPPATCH (labels, EXIF and the like). They belong to the file, not to a user.
CREATE TABLE IF NOT EXISTS dav_props (
  file_id INTEGER NOT NULL REFERENCES filecache(id) ON DELETE CASCADE,
  ns TEXT NOT NULL,
  name TEXT NOT NULL,
  value TEXT NOT NULL,
  PRIMARY KEY (file_id, ns, name)
);
