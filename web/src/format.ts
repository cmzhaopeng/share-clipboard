export function formatSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
  return `${(bytes / 1024 / 1024 / 1024).toFixed(2)} GB`;
}

// folderSummary describes a drive folder's contents, e.g. "12 个文件 · 3.4 MB" or "空文件夹".
// Returns "" when the server sent no counts for it.
export function folderSummary(node: { fileCount?: number; totalSize?: number }): string {
  if (node.fileCount === undefined) return '';
  if (node.fileCount === 0) return '空文件夹';
  return `${node.fileCount} 个文件 · ${formatSize(node.totalSize ?? 0)}`;
}

export function formatTime(iso: string): string {
  const date = new Date(iso);
  const now = new Date();
  const time = date.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  if (date.toDateString() === now.toDateString()) return `今天 ${time}`;
  const yesterday = new Date(now);
  yesterday.setDate(now.getDate() - 1);
  if (date.toDateString() === yesterday.toDateString()) return `昨天 ${time}`;
  const day = `${date.getMonth() + 1}月${date.getDate()}日`;
  return date.getFullYear() === now.getFullYear() ? `${day} ${time}` : `${date.getFullYear()}年${day} ${time}`;
}

// formatDuration rounds the way people talk about waiting: "不到 1 分钟", "约 25 分钟", "约 2 小时 10 分钟".
export function formatDuration(seconds: number): string {
  if (seconds < 60) return '不到 1 分钟';
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `约 ${minutes} 分钟`;
  const rest = Math.round((minutes % 60) / 10) * 10;
  const hours = Math.floor(minutes / 60) + (rest === 60 ? 1 : 0);
  return rest % 60 === 0 ? `约 ${hours} 小时` : `约 ${hours} 小时 ${rest} 分钟`;
}

// formatDay turns "2026-12-25" into "12月25日", with the year when it is not this one.
export function formatDay(day: string): string {
  const [year, month, date] = day.split('-').map(Number);
  const short = `${month}月${date}日`;
  return year === new Date().getFullYear() ? short : `${year}年${short}`;
}
