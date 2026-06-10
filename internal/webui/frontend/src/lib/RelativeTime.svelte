<script lang="ts">
  import { relative, utcStamp, localStamp } from "./time";

  // RelativeTime replaces the vanilla-JS labeler the old layout.html
  // declared inline. It re-renders every 30s so "5 min ago" stays fresh
  // without a page reload, and its tooltip shows both the absolute UTC
  // (the server's view) and the viewer's local-time stamp.
  let { value }: { value: string | null | undefined } = $props();

  // Parsed once per `value` change so a flood of dashboard SSE updates do
  // not re-allocate Date objects per re-render.
  const parsed = $derived(value ? new Date(value) : null);
  const valid = $derived(!!parsed && !Number.isNaN(parsed.getTime()));

  let tick = $state(0);
  $effect(() => {
    const id = setInterval(() => {
      tick++;
    }, 30000);
    return () => clearInterval(id);
  });

  // tick is in the deps so the derived label re-runs on the timer; this is
  // the Svelte-5-runes equivalent of subscribing to a writable store.
  const label = $derived.by(() => {
    void tick;
    return valid && parsed ? relative(parsed) : "—";
  });
  const tooltip = $derived(
    valid && parsed ? `${utcStamp(parsed)}\nLocal: ${localStamp(parsed)}` : "",
  );
  const iso = $derived(valid && parsed ? parsed.toISOString() : "");
</script>

<time class="relative-time" datetime={iso} title={tooltip}>{label}</time>
