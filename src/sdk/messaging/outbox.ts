import type { PendingMessage } from './types';

const DB_NAME = 'mgl_messaging_outbox';
const DB_VERSION = 1;
const STORE_NAME = 'pending_messages';

export class OfflineOutbox {
  private dbPromise: Promise<IDBDatabase | null> | null = null;
  private memoryFallback = new Map<string, PendingMessage>();
  private useMemoryOnly = false;

  private openDB(): Promise<IDBDatabase | null> {
    if (this.useMemoryOnly || typeof indexedDB === 'undefined') {
      this.useMemoryOnly = true;
      return Promise.resolve(null);
    }
    if (this.dbPromise) return this.dbPromise;

    this.dbPromise = new Promise((resolve) => {
      try {
        const req = indexedDB.open(DB_NAME, DB_VERSION);
        req.onupgradeneeded = () => {
          const db = req.result;
          if (!db.objectStoreNames.contains(STORE_NAME)) {
            const store = db.createObjectStore(STORE_NAME, { keyPath: 'client_message_id' });
            store.createIndex('by_conversation', 'conversation_id', { unique: false });
            store.createIndex('by_created_at', 'created_at', { unique: false });
          }
        };
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => {
          this.useMemoryOnly = true;
          resolve(null);
        };
      } catch {
        this.useMemoryOnly = true;
        resolve(null);
      }
    });
    return this.dbPromise;
  }

  async put(item: PendingMessage): Promise<void> {
    // Strip Vue reactive Proxies before persisting to IndexedDB to avoid DataCloneError.
    const plain = clonePlain(item);
    this.memoryFallback.set(plain.client_message_id, plain);
    const db = await this.openDB();
    if (!db) return;

    await new Promise<void>((resolve) => {
      try {
        const tx = db.transaction(STORE_NAME, 'readwrite');
        tx.objectStore(STORE_NAME).put(plain);
        tx.oncomplete = () => resolve();
        tx.onerror = () => {
          if (isStorageFallbackError(tx.error)) {
            this.useMemoryOnly = true;
          }
          resolve();
        };
      } catch (err) {
        if (isStorageFallbackError(err)) {
          this.useMemoryOnly = true;
        }
        resolve();
      }
    });
  }

  async remove(clientMessageId: string): Promise<void> {
    this.memoryFallback.delete(clientMessageId);
    const db = await this.openDB();
    if (!db) return;

    await new Promise<void>((resolve) => {
      try {
        const tx = db.transaction(STORE_NAME, 'readwrite');
        tx.objectStore(STORE_NAME).delete(clientMessageId);
        tx.oncomplete = () => resolve();
        tx.onerror = () => resolve();
      } catch {
        resolve();
      }
    });
  }

  async getAll(): Promise<PendingMessage[]> {
    const db = await this.openDB();
    if (!db) {
      return Array.from(this.memoryFallback.values()).sort((a, b) =>
        a.created_at.localeCompare(b.created_at),
      );
    }

    return new Promise((resolve) => {
      try {
        const tx = db.transaction(STORE_NAME, 'readonly');
        const req = tx.objectStore(STORE_NAME).getAll();
        req.onsuccess = () => {
          const items = (req.result as PendingMessage[]) ?? [];
          items.sort((a, b) => a.created_at.localeCompare(b.created_at));
          this.memoryFallback.clear();
          items.forEach((m) => this.memoryFallback.set(m.client_message_id, m));
          resolve(items);
        };
        req.onerror = () => resolve(Array.from(this.memoryFallback.values()));
      } catch {
        resolve(Array.from(this.memoryFallback.values()));
      }
    });
  }

  /**
   * Resets any in-flight 'sending' records left over from a page refresh/crash back to 'queued'.
   */
  async resetStaleSending(): Promise<PendingMessage[]> {
    const all = await this.getAll();
    for (const item of all) {
      if (item.status === 'sending') {
        item.status = 'queued';
        await this.put(item);
      }
    }
    return all;
  }
}

function clonePlain<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

function isStorageFallbackError(err: unknown): boolean {
  const name = (err as { name?: string } | null)?.name;
  return name === 'QuotaExceededError' || name === 'InvalidStateError' || name === 'UnknownError';
}
