// Reads what a photo or video says about itself: the day it was taken and, for videos, the
// things that stay the same when iOS re-encodes them for a web page.

const MAX_PHOTO_SCAN = 64 * 1024 * 1024;
const MAX_MOVIE_BOX = 64 * 1024 * 1024;

export function isVideo(file: File): boolean {
  return file.type.startsWith('video/') || /\.(mov|mp4|m4v|3gp)$/i.test(file.name);
}

// localDay is a date as "2026-12-25" in the phone's own time zone.
function localDay(date: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}

// plausibleDay returns day unless it is not a real date, or one no phone photo can have
// (cameras with an unset clock write 1970 or 1980; a wrong one may be years ahead).
function plausibleDay(day: string): string {
  const time = Date.parse(`${day}T00:00:00Z`);
  if (Number.isNaN(time) || new Date(time).toISOString().slice(0, 10) !== day) return '';
  return time > Date.parse('1990-01-01') && time < Date.now() + 2 * 86_400_000 ? day : '';
}

// fileMonth is the month to file something under that does not say when it was taken.
export function fileMonth(file: File): string {
  return (plausibleDay(localDay(new Date(file.lastModified))) || localDay(new Date())).slice(0, 7);
}

function indexOfText(data: Uint8Array, text: string, from: number): number {
  for (let at = data.indexOf(text.charCodeAt(0), from); at >= 0; at = data.indexOf(text.charCodeAt(0), at + 1)) {
    let matched = 1;
    while (matched < text.length && data[at + matched] === text.charCodeAt(matched)) matched += 1;
    if (matched === text.length) return at;
  }
  return -1;
}

// tiffDay reads the capture date from the TIFF structure EXIF data is stored in.
function tiffDay(data: Uint8Array, start: number): string {
  try {
    const view = new DataView(data.buffer, data.byteOffset + start);
    const order = view.getUint16(0);
    if (order !== 0x4949 && order !== 0x4d4d) return '';
    const little = order === 0x4949;
    if (view.getUint16(2, little) !== 42) return '';
    // Maps each tag of a directory to where its entry starts.
    const directory = (at: number) => {
      const tags = new Map<number, number>();
      const count = view.getUint16(at, little);
      for (let i = 0; i < count; i += 1) tags.set(view.getUint16(at + 2 + i * 12, little), at + 2 + i * 12);
      return tags;
    };
    const main = directory(view.getUint32(4, little));
    const exifAt = main.get(0x8769);
    const exif = exifAt === undefined ? new Map<number, number>() : directory(view.getUint32(exifAt + 8, little));
    // DateTimeOriginal, DateTimeDigitized, then the file's own DateTime.
    const entry = exif.get(0x9003) ?? exif.get(0x9004) ?? main.get(0x0132);
    if (entry === undefined) return '';
    const at = view.getUint32(entry + 8, little);
    let text = '';
    for (let i = 0; i < 10; i += 1) text += String.fromCharCode(view.getUint8(at + i));
    return /^\d{4}:\d{2}:\d{2}$/.test(text) ? plausibleDay(text.replace(/:/g, '-')) : '';
  } catch {
    return ''; // offsets pointing outside the file
  }
}

// readPhotoDay returns the day a photo was taken ("2026-12-25"), or "" when it does not say.
// JPEG, HEIC and WebP mark their EXIF data with "Exif\0\0", PNG with "eXIf"; a RAW file is one itself.
export async function readPhotoDay(file: File): Promise<string> {
  const data = new Uint8Array(await file.slice(0, MAX_PHOTO_SCAN).arrayBuffer());
  const raw = tiffDay(data, 0);
  if (raw) return raw;
  for (const marker of ['Exif\0\0', 'eXIf']) {
    for (let at = indexOfText(data, marker, 0); at >= 0; at = indexOfText(data, marker, at + 1)) {
      const day = tiffDay(data, at + marker.length);
      if (day) return day;
    }
  }
  return '';
}

// movieBox returns the contents of an MP4/MOV file's "moov" box, which describes the video.
// It may sit at either end of the file, so this hops from box to box.
async function movieBox(file: File): Promise<Uint8Array | null> {
  let offset = 0;
  while (offset + 8 <= file.size) {
    const header = new DataView(await file.slice(offset, offset + 16).arrayBuffer());
    let length = header.getUint32(0);
    let start = 8;
    if (length === 1 && header.byteLength === 16) {
      length = header.getUint32(8) * 2 ** 32 + header.getUint32(12);
      start = 16;
    } else if (length === 0) {
      length = file.size - offset;
    }
    if (length < start) return null;
    if (header.getUint32(4) === 0x6d6f6f76) {
      return length > MAX_MOVIE_BOX ? null : new Uint8Array(await file.slice(offset + start, offset + length).arrayBuffer());
    }
    offset += length;
  }
  return null;
}

export type VideoInfo = {
  takenOn: string; // "" when the file does not say
  month: string;
  // Equal for every copy iOS exports of the same video; "" when the file cannot be read.
  key: string;
};

export async function readVideoInfo(file: File): Promise<VideoInfo> {
  const unknown = { takenOn: '', month: fileMonth(file), key: '' };
  const movie = await movieBox(file);
  if (!movie) return unknown;
  // One character per byte, so positions in the text are positions in the data.
  const text = new TextDecoder('windows-1252').decode(movie);
  const view = new DataView(movie.buffer);
  try {
    // The camera's own note, in local time with its zone: "2026-12-25T09:30:00+0800".
    const taken = /\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}[+-]\d{2}:?\d{2}/.exec(text)?.[0] ?? '';
    const takenOn = plausibleDay(taken.slice(0, 10));

    const head = text.indexOf('mvhd');
    const wide = view.getUint8(head + 4) === 1; // 64-bit times
    const timescale = view.getUint32(head + (wide ? 24 : 16));
    const duration = wide ? view.getUint32(head + 28) * 2 ** 32 + view.getUint32(head + 32) : view.getUint32(head + 20);
    // Seconds since 1904. An exported video carries the time of the export here, so this is
    // good enough to pick a folder but says nothing about when it was taken.
    const created = wide ? view.getUint32(head + 8) * 2 ** 32 + view.getUint32(head + 12) : view.getUint32(head + 8);
    const createdOn = created > 0 ? plausibleDay(localDay(new Date((created - 2_082_844_800) * 1000))) : '';

    let size = '';
    let largest = 0;
    for (let at = text.indexOf('tkhd'); at >= 0; at = text.indexOf('tkhd', at + 4)) {
      const end = at - 4 + view.getUint32(at - 4);
      const [width, height] = [view.getUint32(end - 8) / 65536, view.getUint32(end - 4) / 65536];
      if (width * height > largest) {
        largest = width * height;
        size = `${width}x${height}`;
      }
    }

    const seconds = timescale > 0 ? (duration / timescale).toFixed(2) : '0.00';
    const name = file.name.replace(/\.[^.]*$/, '').toLowerCase();
    return {
      takenOn,
      month: (takenOn || createdOn).slice(0, 7) || unknown.month,
      key: head >= 0 && seconds !== '0.00' ? [name, taken, seconds, size].join('|') : '',
    };
  } catch {
    return unknown; // damaged file: positions pointing outside it
  }
}
