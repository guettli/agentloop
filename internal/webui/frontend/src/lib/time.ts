// Pure helpers behind <RelativeTime>. Splitting them out keeps the rune-y
// component small and lets non-component code (e.g. flash messages saying
// "approved 5 min ago") reuse the same wording.

// relative returns a short human-readable interval between `then` and
// `now`. Matches the vanilla-JS labeler the old layout.html declared
// inline, so screenshots and screen-reader output match the htmx UI.
export function relative(then: Date, now: Date = new Date()): string {
  let ms = now.getTime() - then.getTime();
  if (ms < 0) ms = -ms;
  const s = Math.floor(ms / 1000);
  if (s < 60) return "just now";
  if (s < 3600) {
    const m = Math.floor(s / 60);
    return `${m} min ago`;
  }
  if (s < 86400) {
    const h = Math.floor(s / 3600);
    return `${h} h ago`;
  }
  if (s < 172800) return "yesterday";
  if (s < 604800) return `${Math.floor(s / 86400)} days ago`;
  if (s < 2592000) {
    const w = Math.floor(s / 604800);
    return w === 1 ? "1 week ago" : `${w} weeks ago`;
  }
  return new Date(now.getTime() - ms).toISOString().slice(0, 10);
}

// utcStamp / localStamp are used by the RelativeTime tooltip so the viewer
// sees both the absolute UTC and their own local time.
export function utcStamp(d: Date): string {
  return d.toISOString().replace("T", " ").replace(/\.\d+Z$/, " UTC");
}

export function localStamp(d: Date): string {
  try {
    return d.toLocaleString();
  } catch {
    return d.toISOString();
  }
}
