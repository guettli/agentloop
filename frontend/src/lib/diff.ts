// Minimal, dependency-free line-based diff.
//
// Uses Myers' longest-common-subsequence (via dynamic programming) to produce
// a unified sequence of "keep this line", "remove this line", "add this line"
// records. The plan-diff page renders those directly as coloured rows; the
// implementation stays tiny so the SPA bundle does not grow.

export type DiffOp = "ctx" | "add" | "del";

export interface DiffLine {
  op: DiffOp;
  text: string;
}

// diffLines returns the sequence of context/add/delete records that turns
// `a` into `b`, one line per record. Both inputs are split on "\n"; a
// trailing newline is preserved as a final empty string so a diff on lines
// with/without trailing newline is honest.
export function diffLines(a: string, b: string): DiffLine[] {
  const aLines = a.split("\n");
  const bLines = b.split("\n");
  const n = aLines.length;
  const m = bLines.length;

  // dp[i][j] = length of LCS of aLines[0..i) and bLines[0..j). Allocated as a
  // single Int32Array of (n+1)*(m+1) cells to avoid per-row array overhead.
  const stride = m + 1;
  const dp = new Int32Array((n + 1) * stride);
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      if (aLines[i] === bLines[j]) {
        dp[i * stride + j] = dp[(i + 1) * stride + (j + 1)] + 1;
      } else {
        const down = dp[(i + 1) * stride + j];
        const right = dp[i * stride + (j + 1)];
        dp[i * stride + j] = down > right ? down : right;
      }
    }
  }

  const out: DiffLine[] = [];
  let i = 0;
  let j = 0;
  while (i < n && j < m) {
    if (aLines[i] === bLines[j]) {
      out.push({ op: "ctx", text: aLines[i] });
      i++;
      j++;
    } else if (dp[(i + 1) * stride + j] >= dp[i * stride + (j + 1)]) {
      out.push({ op: "del", text: aLines[i] });
      i++;
    } else {
      out.push({ op: "add", text: bLines[j] });
      j++;
    }
  }
  while (i < n) out.push({ op: "del", text: aLines[i++] });
  while (j < m) out.push({ op: "add", text: bLines[j++] });
  return out;
}
