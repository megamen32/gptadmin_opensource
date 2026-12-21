use cap_std::ambient_authority;
use cap_std::fs::{Dir, DirBuilder, DirBuilderExt, OpenOptions, OpenOptionsExt, PermissionsExt};
use std::fs;
use std::io::{self, Write};
use std::path::Path;
use tempfile::TempDir;

fn single_entry(dir: &Path) -> io::Result<String> {
    let invalid = || io::Error::new(io::ErrorKind::InvalidData, "expected one paired connection");
    let mut entries = fs::read_dir(dir)?;
    let entry = entries.next().ok_or_else(invalid)??;
    if entries.next().transpose()?.is_some() || entry.file_type()?.is_symlink() {
        return Err(invalid());
    }
    entry.file_name().into_string().map_err(|_| invalid())
}

// Use the target accepted by the CLI, never a path from an unverified ticket.
pub(super) fn paired_target(root: &Path) -> io::Result<String> {
    let dir = root.join("connections");
    let host = single_entry(&dir)?;
    let file = single_entry(&dir.join(&host))?;
    let service = file
        .strip_suffix(".json")
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "missing paired service"))?;
    Ok(format!("{host}/{service}"))
}

pub(super) fn save(source: &TempDir, target: &str, destination: &Path) -> io::Result<()> {
    let path = format!("connections/{target}.json");
    let data = fs::read(source.path().join(&path))?;
    let root = Dir::open_ambient_dir(destination, ambient_authority())?;
    let parent = Path::new(&path).parent().unwrap();
    let mut dirs = DirBuilder::new();
    dirs.recursive(true).mode(0o700);
    root.create_dir_with(parent, &dirs)?;
    let tmp = format!(
        "{path}.{}",
        source.path().file_name().unwrap().to_string_lossy()
    );
    let mut options = OpenOptions::new();
    options.write(true).create_new(true).mode(0o600);
    let mut file = root.open_with(&tmp, &options)?;
    let result = (|| {
        file.write_all(&data)?;
        file.sync_all()?;
        drop(file);
        match root.hard_link(&tmp, &root, &path) {
            Ok(()) => Ok(()),
            Err(err) if err.kind() == io::ErrorKind::AlreadyExists => {
                let info = root.symlink_metadata(&path)?;
                if info.is_file()
                    && info.permissions().mode() & 0o077 == 0
                    && info.len() == data.len() as u64
                    && root.read(&path)? == data
                {
                    return Ok(());
                }
                Err(io::Error::new(
                    io::ErrorKind::AlreadyExists,
                    "connection_conflict",
                ))
            }
            Err(err) => Err(err),
        }
    })();
    let cleanup = root.remove_file(tmp);
    result.and(cleanup)
}
