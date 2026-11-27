// Scroll synchronization feature
import { uiStore, uiActions, selectSyncScrollEnabled } from '@/store';
import { SYNC_SCROLL } from '@/constants';

let programmaticSuppressedUntil = 0;

/**
 * Temporarily suppress scroll synchronization during programmatic jumps
 */
export function suppressSyncScroll(durationMs: number = SYNC_SCROLL.PROGRAMMATIC_SUPPRESS_MS): void {
  if (durationMs <= 0) return;
  programmaticSuppressedUntil = Math.max(programmaticSuppressedUntil, Date.now() + durationMs);
}

/**
 * Clear programmatic scroll-sync suppression immediately (e.g. on user input)
 */
export function clearSyncScrollSuppression(): void {
  programmaticSuppressedUntil = 0;
}

/**
 * Setup synchronized scrolling between two containers
 */
export function setupSyncScroll(
  leftContainer: HTMLElement,
  rightContainer: HTMLElement
): () => void {
  let syncTimeout: ReturnType<typeof setTimeout> | null = null;
  let isPairSyncing = false;

  const handleScroll = (source: HTMLElement, target: HTMLElement) => {
    const state = uiStore.getState();
    if (
      !state.syncScrollEnabled ||
      state.isSyncing ||
      isPairSyncing ||
      Date.now() < programmaticSuppressedUntil
    ) {
      return;
    }

    let nextScrollTop: number;
    if (state.syncScrollMode === 'percentage') {
      const sourceMaxScroll = source.scrollHeight - source.clientHeight;
      const targetMaxScroll = target.scrollHeight - target.clientHeight;
      if (sourceMaxScroll <= 0 || targetMaxScroll <= 0) {
        return;
      }
      const scrollPercentage = source.scrollTop / sourceMaxScroll;
      nextScrollTop = scrollPercentage * targetMaxScroll;
    } else {
      if (source.scrollHeight <= 0 || target.scrollHeight <= 0) {
        return;
      }
      const ratio = source.scrollTop / source.scrollHeight;
      nextScrollTop = ratio * target.scrollHeight;
    }

    isPairSyncing = true;
    uiActions.setIsSyncing(true);

    if (syncTimeout !== null) {
      globalThis.clearTimeout(syncTimeout);
    }

    target.scrollTop = nextScrollTop;

    syncTimeout = globalThis.setTimeout(() => {
      syncTimeout = null;
      isPairSyncing = false;
      uiActions.setIsSyncing(false);
    }, SYNC_SCROLL.DEBOUNCE_MS);
  };

  const leftHandler = () => handleScroll(leftContainer, rightContainer);
  const rightHandler = () => handleScroll(rightContainer, leftContainer);
  const handleUserInteraction = () => clearSyncScrollSuppression();
  const interactionEvents = ['wheel', 'pointerdown', 'touchstart'] as const;

  leftContainer.addEventListener('scroll', leftHandler);
  rightContainer.addEventListener('scroll', rightHandler);
  for (const eventName of interactionEvents) {
    leftContainer.addEventListener(eventName, handleUserInteraction, { passive: true });
    rightContainer.addEventListener(eventName, handleUserInteraction, { passive: true });
  }

  // Return cleanup function
  return () => {
    leftContainer.removeEventListener('scroll', leftHandler);
    rightContainer.removeEventListener('scroll', rightHandler);
    for (const eventName of interactionEvents) {
      leftContainer.removeEventListener(eventName, handleUserInteraction);
      rightContainer.removeEventListener(eventName, handleUserInteraction);
    }
    if (syncTimeout !== null) {
      globalThis.clearTimeout(syncTimeout);
      syncTimeout = null;
    }
    if (isPairSyncing) {
      isPairSyncing = false;
      uiActions.setIsSyncing(false);
    }
  };
}

/**
 * Set sync scroll enabled state and persist to browser storage
 */
export function setSyncScrollEnabled(enabled: boolean): void {
  uiActions.setSyncScrollEnabled(enabled);
}

/**
 * Bind checkbox UI control to sync scroll preference and cross-tab storage sync
 */
export function setupSyncScrollControl(checkbox: HTMLInputElement): () => void {
  checkbox.checked = uiStore.getState().syncScrollEnabled;

  const handleChange = () => {
    uiActions.setSyncScrollEnabled(checkbox.checked);
  };
  checkbox.addEventListener('change', handleChange);

  const unsubscribeStore = uiStore.subscribeToSelector(selectSyncScrollEnabled, (enabled) => {
    checkbox.checked = enabled;
  });

  const handleStorage = (event: StorageEvent) => {
    if (event.key === SYNC_SCROLL.STORAGE_KEY) {
      uiActions.setSyncScrollEnabled(event.newValue === 'true', { persist: false });
    } else if (event.key === null) {
      uiActions.setSyncScrollEnabled(false, { persist: false });
    }
  };

  const hasWindowStorageListener =
    typeof window !== 'undefined' && typeof window.addEventListener === 'function';
  if (hasWindowStorageListener) {
    window.addEventListener('storage', handleStorage);
  }

  return () => {
    checkbox.removeEventListener('change', handleChange);
    unsubscribeStore();
    if (hasWindowStorageListener && typeof window.removeEventListener === 'function') {
      window.removeEventListener('storage', handleStorage);
    }
  };
}

/**
 * Toggle sync scroll
 */
export function toggleSyncScroll(): void {
  uiActions.toggleSyncScroll();
}

/**
 * Get sync scroll state
 */
export function isSyncScrollEnabled(): boolean {
  return uiStore.getState().syncScrollEnabled;
}
