// Shared helpers for the attachment picker (issue #1318). Kept dependency-free
// and framework-agnostic so the button component and any caller build the same
// markdown snippet.

import type { AttachmentUpload } from "./api/client";

// attachmentMarkdown renders the markdown to insert for one uploaded file:
// an inline image (`![name](url)`) when the server served it as an image,
// otherwise a plain link (`[name](url)`). The server only reports an `image/*`
// content-type for the raster types it serves inline; everything else (incl.
// SVG/HTML, which it forces to download) becomes a link.
export function attachmentMarkdown(a: AttachmentUpload): string {
  const alt = a.filename.replace(/[[\]]/g, "");
  if (a.contentType.startsWith("image/")) {
    return `![${alt}](${a.url})`;
  }
  return `[${alt}](${a.url})`;
}

// appendSnippet returns text with snippet appended, separated by a blank line
// when text is non-empty, so successive inserts stay readable in the textarea.
export function appendSnippet(text: string, snippet: string): string {
  if (text.trim() === "") return snippet;
  const sep = text.endsWith("\n") ? "" : "\n";
  return `${text}${sep}\n${snippet}`;
}
