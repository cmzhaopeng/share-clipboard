// Turns a drag-and-drop or a folder picker into plain files plus the folder each one sits in.
// A dropped folder arrives in dataTransfer.files as a single unreadable "file"; uploading it
// failed like a dropped connection and retried for a minute. Walking the entries instead
// finds the real files inside, including subfolders.

export type PickedFile = {
  file: File;
  // Folder path relative to what was dropped or picked, "" for top-level files ("a/b").
  dir: string;
};

export type Picked = {
  files: PickedFile[];
  // Folders with nothing in them, so the drive can still create them.
  emptyDirs: string[];
  // How many top-level folders were dropped or picked.
  folders: number;
};

// System clutter that nobody means to upload.
const JUNK = new Set(['.DS_Store', 'Thumbs.db', 'desktop.ini']);

function parentDir(path: string): string {
  const cut = path.lastIndexOf('/');
  return cut < 0 ? '' : path.slice(0, cut);
}

function readAll(reader: FileSystemDirectoryReader): Promise<FileSystemEntry[]> {
  // readEntries returns at most ~100 entries per call; keep reading until it returns none.
  return new Promise((resolve, reject) => {
    const all: FileSystemEntry[] = [];
    const next = () =>
      reader.readEntries((batch) => {
        if (batch.length === 0) resolve(all);
        else {
          all.push(...batch);
          next();
        }
      }, reject);
    next();
  });
}

function fileOf(entry: FileSystemFileEntry): Promise<File> {
  return new Promise((resolve, reject) => entry.file(resolve, reject));
}

async function walk(entry: FileSystemEntry, dir: string, out: Picked) {
  if (entry.isFile) {
    if (!JUNK.has(entry.name)) out.files.push({ file: await fileOf(entry as FileSystemFileEntry), dir });
    return;
  }
  if (!entry.isDirectory) return;
  const path = dir ? `${dir}/${entry.name}` : entry.name;
  const children = await readAll((entry as FileSystemDirectoryEntry).createReader());
  if (children.length === 0) out.emptyDirs.push(path);
  for (const child of children) await walk(child, path, out);
}

// Call synchronously inside the drop handler: the item list is emptied once the event ends.
export function pickedFromDrop(dataTransfer: DataTransfer): Promise<Picked> {
  const entries = Array.from(dataTransfer.items ?? [])
    .filter((item) => item.kind === 'file')
    .map((item) => item.webkitGetAsEntry?.() ?? null);
  if (entries.length === 0 || entries.some((entry) => entry === null)) {
    // No entry API: plain files only.
    return Promise.resolve({ files: Array.from(dataTransfer.files).map((file) => ({ file, dir: '' })), emptyDirs: [], folders: 0 });
  }
  return (async () => {
    const out: Picked = { files: [], emptyDirs: [], folders: 0 };
    for (const entry of entries as FileSystemEntry[]) {
      if (entry.isDirectory) out.folders += 1;
      await walk(entry, '', out);
    }
    return out;
  })();
}

// For <input webkitdirectory>: each file carries its path below the picked folder's parent.
export function pickedFromFolderInput(files: FileList): Picked {
  const out: Picked = { files: [], emptyDirs: [], folders: 0 };
  const roots = new Set<string>();
  for (const file of Array.from(files)) {
    if (JUNK.has(file.name)) continue;
    const dir = parentDir(file.webkitRelativePath || file.name);
    roots.add(dir.split('/')[0]);
    out.files.push({ file, dir });
  }
  out.folders = roots.size;
  return out;
}

export const supportsFolderPicker = typeof document !== 'undefined' && 'webkitdirectory' in document.createElement('input');
