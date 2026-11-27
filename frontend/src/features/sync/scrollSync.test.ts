import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { SYNC_SCROLL } from '@/constants';
import { uiActions, uiStore } from '@/store';
import {
  clearSyncScrollSuppression,
  isSyncScrollEnabled,
  setSyncScrollEnabled,
  setupSyncScroll,
  setupSyncScrollControl,
  suppressSyncScroll,
} from './scrollSync';

type EventHandler = (event: unknown) => void;

class FakeEmitter {
  private listeners = new Map<string, Set<EventHandler>>();

  addEventListener(type: string, listener: EventHandler): void {
    let set = this.listeners.get(type);
    if (!set) {
      set = new Set();
      this.listeners.set(type, set);
    }
    set.add(listener);
  }

  removeEventListener(type: string, listener: EventHandler): void {
    this.listeners.get(type)?.delete(listener);
  }

  dispatch(type: string, event: unknown = {}): void {
    const handlers = this.listeners.get(type);
    if (!handlers) return;
    for (const handler of handlers) {
      handler(event);
    }
  }
}

class FakeScrollContainer extends FakeEmitter {
  scrollTop = 0;
  scrollHeight: number;
  clientHeight: number;

  constructor(scrollHeight = 1000, clientHeight = 200) {
    super();
    this.scrollHeight = scrollHeight;
    this.clientHeight = clientHeight;
  }

  scrollToTop(value: number): void {
    this.scrollTop = value;
    this.dispatch('scroll', {});
  }
}

class FakeCheckbox extends FakeEmitter {
  checked = false;

  toggleTo(value: boolean): void {
    this.checked = value;
    this.dispatch('change', {});
  }
}

function createMemoryStorage(): Storage {
  const data = new Map<string, string>();
  return {
    get length() {
      return data.size;
    },
    clear() {
      data.clear();
    },
    getItem(key: string) {
      return data.has(key) ? data.get(key)! : null;
    },
    key(index: number) {
      return Array.from(data.keys())[index] ?? null;
    },
    removeItem(key: string) {
      data.delete(key);
    },
    setItem(key: string, value: string) {
      data.set(key, value);
    },
  };
}

let cleanups: Array<() => void> = [];
let storage: Storage;
let fakeWindow: FakeEmitter;

beforeEach(() => {
  vi.useFakeTimers();
  storage = createMemoryStorage();
  fakeWindow = new FakeEmitter();
  vi.stubGlobal('localStorage', storage);
  vi.stubGlobal('window', fakeWindow);
  clearSyncScrollSuppression();
  uiActions.reset();
});

afterEach(() => {
  for (const cleanup of cleanups.splice(0)) {
    cleanup();
  }
  clearSyncScrollSuppression();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  uiActions.reset();
});

describe('scrollSync option and persistence', () => {
  it('defaults to disabled when localStorage is empty, missing, throws, or invalid', () => {
    expect(isSyncScrollEnabled()).toBe(false);
    expect(uiStore.getState().syncScrollEnabled).toBe(false);

    storage.setItem(SYNC_SCROLL.STORAGE_KEY, 'invalid');
    uiActions.reset();
    expect(isSyncScrollEnabled()).toBe(false);

    vi.stubGlobal('localStorage', {
      getItem: () => {
        throw new Error('blocked');
      },
    });
    uiActions.reset();
    expect(isSyncScrollEnabled()).toBe(false);

    vi.unstubAllGlobals();
    uiActions.reset();
    expect(isSyncScrollEnabled()).toBe(false);
  });

  it('keeps left and right containers scrolling independently by default', () => {
    const left = new FakeScrollContainer(1000, 200);
    const right = new FakeScrollContainer(1200, 200);
    cleanups.push(
      setupSyncScroll(left as unknown as HTMLElement, right as unknown as HTMLElement)
    );

    left.scrollToTop(400);
    expect(right.scrollTop).toBe(0);

    right.scrollToTop(300);
    expect(left.scrollTop).toBe(400);
  });

  it('persists enabled state and syncs scroll bidirectionally without feedback loops', () => {
    const left = new FakeScrollContainer(1000, 200); // max = 800
    const right = new FakeScrollContainer(1800, 200); // max = 1600
    cleanups.push(
      setupSyncScroll(left as unknown as HTMLElement, right as unknown as HTMLElement)
    );

    setSyncScrollEnabled(true);
    expect(isSyncScrollEnabled()).toBe(true);
    expect(storage.getItem(SYNC_SCROLL.STORAGE_KEY)).toBe('true');

    // Left -> Right (50% = 400 -> 800)
    left.scrollToTop(400);
    expect(right.scrollTop).toBe(800);
    expect(uiStore.getState().isSyncing).toBe(true);

    // Feedback scroll on right while isSyncing is true should be ignored
    right.scrollToTop(100);
    expect(left.scrollTop).toBe(400);

    // After debounce, reverse direction works (Right -> Left)
    vi.advanceTimersByTime(SYNC_SCROLL.DEBOUNCE_MS);
    expect(uiStore.getState().isSyncing).toBe(false);

    right.scrollToTop(400); // 25% of 1600 -> 200 of 800
    expect(left.scrollTop).toBe(200);
  });

  it('guards against zero or negative scroll ranges without NaN or stuck lock', () => {
    const left = new FakeScrollContainer(200, 200);
    const right = new FakeScrollContainer(1000, 200);
    cleanups.push(
      setupSyncScroll(left as unknown as HTMLElement, right as unknown as HTMLElement)
    );

    setSyncScrollEnabled(true);
    left.scrollToTop(50);

    expect(right.scrollTop).toBe(0);
    expect(Number.isNaN(right.scrollTop)).toBe(false);
    expect(uiStore.getState().isSyncing).toBe(false);
  });

  it('persists disabled state and immediately restores independent scrolling', () => {
    const left = new FakeScrollContainer(1000, 200);
    const right = new FakeScrollContainer(1000, 200);
    cleanups.push(
      setupSyncScroll(left as unknown as HTMLElement, right as unknown as HTMLElement)
    );

    setSyncScrollEnabled(true);
    left.scrollToTop(200);
    expect(right.scrollTop).toBe(200);

    vi.advanceTimersByTime(SYNC_SCROLL.DEBOUNCE_MS);
    setSyncScrollEnabled(false);
    expect(storage.getItem(SYNC_SCROLL.STORAGE_KEY)).toBe('false');

    left.scrollToTop(600);
    expect(right.scrollTop).toBe(200);
  });

  it('restores saved browser preference across reloads', () => {
    storage.setItem(SYNC_SCROLL.STORAGE_KEY, 'true');
    uiActions.reset();
    expect(isSyncScrollEnabled()).toBe(true);

    storage.setItem(SYNC_SCROLL.STORAGE_KEY, 'false');
    uiActions.reset();
    expect(isSyncScrollEnabled()).toBe(false);
  });

  it('binds checkbox UI control and syncs cross-tab storage events without echo writes', () => {
    storage.setItem(SYNC_SCROLL.STORAGE_KEY, 'true');
    uiActions.reset();

    const checkbox = new FakeCheckbox();
    cleanups.push(setupSyncScrollControl(checkbox as unknown as HTMLInputElement));
    expect(checkbox.checked).toBe(true);

    checkbox.toggleTo(false);
    expect(isSyncScrollEnabled()).toBe(false);
    expect(storage.getItem(SYNC_SCROLL.STORAGE_KEY)).toBe('false');

    setSyncScrollEnabled(true);
    expect(checkbox.checked).toBe(true);

    const setItemSpy = vi.spyOn(storage, 'setItem');
    fakeWindow.dispatch('storage', { key: SYNC_SCROLL.STORAGE_KEY, newValue: 'false' });
    expect(isSyncScrollEnabled()).toBe(false);
    expect(checkbox.checked).toBe(false);
    expect(setItemSpy).not.toHaveBeenCalled();

    fakeWindow.dispatch('storage', { key: SYNC_SCROLL.STORAGE_KEY, newValue: 'true' });
    expect(isSyncScrollEnabled()).toBe(true);
    expect(checkbox.checked).toBe(true);

    fakeWindow.dispatch('storage', { key: null, newValue: null });
    expect(isSyncScrollEnabled()).toBe(false);
    expect(checkbox.checked).toBe(false);
    expect(setItemSpy).not.toHaveBeenCalled();
  });

  it('suppresses programmatic diff-jump scroll and resumes immediately on user interaction', () => {
    const left = new FakeScrollContainer(1000, 200);
    const right = new FakeScrollContainer(1000, 200);
    cleanups.push(
      setupSyncScroll(left as unknown as HTMLElement, right as unknown as HTMLElement)
    );

    setSyncScrollEnabled(true);
    suppressSyncScroll(500);

    left.scrollToTop(300);
    expect(right.scrollTop).toBe(0);

    // User wheel interaction immediately clears suppression
    left.dispatch('wheel', {});
    left.scrollToTop(400);
    expect(right.scrollTop).toBe(400);

    // Or suppression expires naturally after duration
    vi.advanceTimersByTime(SYNC_SCROLL.DEBOUNCE_MS);
    suppressSyncScroll(500);
    left.scrollToTop(100);
    expect(right.scrollTop).toBe(400);

    vi.advanceTimersByTime(500);
    left.scrollToTop(500);
    expect(right.scrollTop).toBe(500);
  });
});
