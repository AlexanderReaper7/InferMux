<script lang="ts">
  // A body's audio, played from the daemon (0031, 7).
  let { src }: { src: string } = $props();
  let failed = $state<number | null>(null);

  // The player's error does not say why, so the daemon is asked.
  async function why() {
    failed = await fetch(src, { method: "HEAD" }).then((r) => r.status, () => 0);
  }
</script>

{#if failed === null}
  <audio class="w-full" controls preload="metadata" {src} onerror={why}></audio>
{:else}
  <div class="text-sm text-neutral-500">
    {failed === 404 ? "The daemon no longer holds this audio. It keeps the last 20 requests'." : "The browser could not play this audio."}
  </div>
{/if}
