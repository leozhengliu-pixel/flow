/** Lightweight TTL map used by archived model loaders (the reference app LoaderResultCache ≈ 2 min). */
const DEFAULT_TTL_MS = 2 * 60 * 1000;

type Entry<T> = { value: T; expiresAt: number };

export class LoaderResultCache<T> {
  private readonly store = new Map<string, Entry<T>>();
  private readonly ttlMs: number;
  private readonly maxEntries: number;

  constructor(ttlMs = DEFAULT_TTL_MS, maxEntries = Infinity) {
    this.ttlMs = ttlMs;
    this.maxEntries = maxEntries;
  }

  get(key: string): T | undefined {
    const entry = this.store.get(key);
    if (!entry) return undefined;
    if (Date.now() > entry.expiresAt) {
      this.store.delete(key);
      return undefined;
    }
    return entry.value;
  }

  has(key: string) {
    return this.get(key) !== undefined;
  }

  set(key: string, value: T) {
    this.store.delete(key);
    this.store.set(key, { value, expiresAt: Date.now() + this.ttlMs });
    if (this.store.size > this.maxEntries) {
      const oldest = this.store.keys().next();
      if (!oldest.done) this.store.delete(oldest.value);
    }
  }

  expireMatching(matches: (key: string) => boolean) {
    for (const key of this.store.keys()) if (matches(key)) this.store.delete(key);
  }

  expire(key?: string) {
    if (key) this.store.delete(key);
    else this.store.clear();
  }
}
