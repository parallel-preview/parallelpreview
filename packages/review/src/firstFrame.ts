// A product page that just opened has not drawn its first frame yet, so capture fails (iOS drawHierarchy returns false).
// Wait for it before recording instead of giving up after the first failures. Stop waiting if the view is hidden or closed.
export async function waitForFirstFrame<T>(capture: () => Promise<T>, {
  timeoutMs = 15_000,
  intervalMs = 300,
  now = Date.now,
  sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms)),
}: { timeoutMs?: number; intervalMs?: number; now?: () => number; sleep?: (ms: number) => Promise<void> } = {}): Promise<T> {
  const deadline = now() + timeoutMs;
  for (;;) {
    try { return await capture(); }
    catch (error) {
      if (now() >= deadline || /hidden|closed/i.test(String(error))) throw error;
      await sleep(intervalMs);
    }
  }
}
