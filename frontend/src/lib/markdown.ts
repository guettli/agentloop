// Minimal, dependency-free markdown renderer for issue bodies (the plan).
//
// Safety first: the entire input is HTML-escaped BEFORE any markup is applied,
// so a forge issue body can never inject elements or attributes. Only a small,
// well-known subset is then re-introduced — headings, fenced/inline code,
// bold/italic, links (http/https only, including bare autolinked URLs),
// unordered lists, and GFM tables — which keeps the bundle tiny and the output
// safe without a parser dependency.

export function escapeHtml(s: string): string {
  return s
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

// Exported so callers rendering a single line of markdown (e.g. a plan
// question in QuestionsForm) can reuse the same inline transforms without
// invoking the block-level pipeline. When repoBase (a forge repo HTML root
// such as https://github.com/owner/repo) is supplied, bare `#NNN` issue/PR
// references are linkified to repoBase/issues/NNN — GitHub redirects
// /issues/NNN to /pull/NNN for PRs, so one target covers both. Bare http(s)
// URLs are autolinked regardless of repoBase.
export function inline(s: string, repoBase?: string): string {
  // Stash-and-restore: inline code spans and link anchors are pulled out into
  // NUL-delimited placeholders before the `#NNN` rule runs, so a `#123` inside
  // `<code>` or inside a link href can never be linkified. The placeholders use
  // U+0000, which escapeHtml leaves untouched and which never appears in a real
  // forge body, so it cannot collide with user content.
  const stash: string[] = [];
  const keep = (html: string): string => {
    stash.push(html);
    return `\u0000${stash.length - 1}\u0000`;
  };

  // Inline code first so its contents are not further transformed.
  s = s.replace(/`([^`]+)`/g, (_m, code) => keep(`<code>${code}</code>`));
  // Images before links (else `![alt](url)` is half-matched as a link) and
  // before bold/italic so the alt text is stashed intact. Only http(s) absolute
  // targets survive — the same strict allowlist as links — so an attachment
  // (issue #1318) renders inline while `javascript:`/`data:` sources cannot.
  // The alt and src are already HTML-escaped, so the quoted attributes are safe.
  s = s.replace(
    /!\[([^\]]*)\]\((https?:\/\/[^\s)]+)\)/g,
    (_m, alt, src) => keep(`<img src="${src}" alt="${alt}" loading="lazy" />`),
  );
  s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
  s = s.replace(/(^|[^*])\*([^*]+)\*/g, "$1<em>$2</em>");
  // Links: only http(s) targets survive (already escaped, so quotes are safe).
  s = s.replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g, (_m, text, href) =>
    keep(`<a href="${href}" target="_blank" rel="noreferrer">${text}</a>`),
  );
  // Bare `#NNN` references. Code spans and link anchors are already stashed, so
  // the only remaining risk is a word char immediately before the `#` (e.g.
  // `foo#985`, or a stray `##123`); the (^|[^\w]) boundary excludes those while
  // still firing after inline markup such as `<strong>#985</strong>` where the
  // `#` follows ">". The `\d+\b` core leaves `#985b` unlinked, matching the
  // forge's own autolink behavior.
  if (repoBase) {
    s = s.replace(
      /(^|[^\w])#(\d+)\b/g,
      (_m, pre, n) =>
        `${pre}<a href="${repoBase}/issues/${n}" target="_blank" rel="noreferrer">#${n}</a>`,
    );
  }
  // Bare URLs: linkify naked http(s) URLs. Runs after the markdown-link, image
  // and `#NNN` rules and after code/anchor/image HTML is stashed, so a URL
  // already inside a `<code>` span or a [text](url) anchor is never double-
  // linked (the stashed run stops the match at the U+0000 placeholder). The
  // leading `(^|[^"=\/])` boundary is a belt-and-suspenders guard so the rule
  // can never fire on the tail of a URL sitting inside a stashed anchor's
  // href="…". Trailing sentence punctuation and unbalanced closers are left
  // outside the link, matching GFM/forge autolinking. The matched run is
  // already HTML-escaped, so `&` arrives as `&amp;` (valid in an href) and a
  // `<`-stopped core cannot swallow injected markup.
  s = s.replace(/(^|[^"=\/])(https?:\/\/[^\s<]+)/g, (_m, pre, url) => {
    const trailing = url.match(/[.,;:!?)\]}]+$/)?.[0] ?? "";
    const clean = url.slice(0, url.length - trailing.length);
    return `${pre}${keep(`<a href="${clean}" target="_blank" rel="noreferrer">${clean}</a>`)}${trailing}`;
  });
  // Restore stashed code/anchor HTML.
  s = s.replace(/\u0000(\d+)\u0000/g, (_m, i) => stash[Number(i)]);
  return s;
}

// A GFM table separator row: pipes and dash runs, with optional ":" alignment
// markers. We accept one-or-more dashes per cell to stay permissive.
const tableSepRe = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)+\|?\s*$/;

// Splits a table row into trimmed cell strings, stripping the optional
// leading/trailing pipes that GFM allows.
function splitTableRow(line: string): string[] {
  let s = line.trim();
  if (s.startsWith("|")) s = s.slice(1);
  if (s.endsWith("|")) s = s.slice(0, -1);
  return s.split("|").map((c) => c.trim());
}

function renderTable(header: string[], rows: string[][], repoBase?: string): string {
  const thead = `<thead><tr>${header.map((c) => `<th>${inline(c, repoBase)}</th>`).join("")}</tr></thead>`;
  const tbody = `<tbody>${rows
    .map((r) => `<tr>${r.map((c) => `<td>${inline(c, repoBase)}</td>`).join("")}</tr>`)
    .join("")}</tbody>`;
  // Wrapped so a table wider than its container scrolls sideways instead of
  // overflowing the card — the timeline table is easily too wide for a phone
  // (issue #1051). The wrapper carries the overflow; the table keeps its
  // global styling.
  return `<div class="md-table-wrap"><table>${thead}${tbody}</table></div>`;
}

// renderMarkdown returns a sanitized HTML string for the {@html} directive.
// When repoBase is supplied, bare `#NNN` references are linkified (see inline).
export function renderMarkdown(src: string, repoBase?: string): string {
  if (!src) return "";
  const escaped = escapeHtml(src);
  const lines = escaped.split("\n");
  const out: string[] = [];
  let inCode = false;
  let codeBuf: string[] = [];
  let listBuf: string[] = [];
  let paraBuf: string[] = [];

  const flushPara = () => {
    if (paraBuf.length) {
      out.push(`<p>${inline(paraBuf.join(" "), repoBase)}</p>`);
      paraBuf = [];
    }
  };
  const flushList = () => {
    if (listBuf.length) {
      out.push(`<ul>${listBuf.map((li) => `<li>${inline(li, repoBase)}</li>`).join("")}</ul>`);
      listBuf = [];
    }
  };

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (line.trim().startsWith("```")) {
      if (inCode) {
        out.push(`<pre class="pre"><code>${codeBuf.join("\n")}</code></pre>`);
        codeBuf = [];
        inCode = false;
      } else {
        flushPara();
        flushList();
        inCode = true;
      }
      continue;
    }
    if (inCode) {
      codeBuf.push(line);
      continue;
    }
    const heading = /^(#{1,6})\s+(.*)$/.exec(line);
    if (heading) {
      flushPara();
      flushList();
      const level = heading[1].length;
      out.push(`<h${level}>${inline(heading[2], repoBase)}</h${level}>`);
      continue;
    }
    const li = /^\s*[-*]\s+(.*)$/.exec(line);
    if (li) {
      flushPara();
      listBuf.push(li[1]);
      continue;
    }
    // Drop standalone HTML comment lines. Managed blocks are delimited by
    // "<!-- agentloop:... -->" markers (see extractManagedSection); rendered
    // verbatim they show up as literal text lines wrapping the collapsible
    // timeline block, so we swallow them the way a real markdown renderer
    // would (issue #1051).
    const trimmed = line.trim();
    if (/^&lt;!--.*--&gt;$/.test(trimmed)) {
      flushPara();
      flushList();
      continue;
    }
    // Raw <details>/<summary> passthrough. Everything was escaped up front, so
    // these arrive in their escaped form; we re-introduce only the exact,
    // attribute-free tags — same "escape everything, re-add a known-safe
    // subset" model the rest of the renderer follows. This lets the
    // server-rendered agentloop:timeline block collapse like it does on the
    // forge (issue #1051) instead of showing its wrapper as literal text.
    if (trimmed === "&lt;details&gt;") {
      flushPara();
      flushList();
      out.push("<details>");
      continue;
    }
    if (trimmed === "&lt;/details&gt;") {
      flushPara();
      flushList();
      out.push("</details>");
      continue;
    }
    const summary = /^&lt;summary&gt;(.*)&lt;\/summary&gt;$/.exec(trimmed);
    if (summary) {
      flushPara();
      flushList();
      out.push(`<summary>${inline(summary[1], repoBase)}</summary>`);
      continue;
    }
    // GFM table: a header row whose successor is the separator. Detect by
    // lookahead so a row of cells that happens to live inside a paragraph
    // (no separator following) keeps its original prose rendering.
    if (
      line.includes("|") &&
      i + 1 < lines.length &&
      tableSepRe.test(lines[i + 1])
    ) {
      flushPara();
      flushList();
      const header = splitTableRow(line);
      const rows: string[][] = [];
      i += 2;
      while (i < lines.length && lines[i].includes("|") && lines[i].trim() !== "") {
        rows.push(splitTableRow(lines[i]));
        i++;
      }
      i--; // counteract the for-loop increment
      out.push(renderTable(header, rows, repoBase));
      continue;
    }
    if (line.trim() === "") {
      flushPara();
      flushList();
      continue;
    }
    flushList();
    paraBuf.push(line);
  }
  if (inCode) out.push(`<pre class="pre"><code>${codeBuf.join("\n")}</code></pre>`);
  flushPara();
  flushList();
  return out.join("\n");
}
