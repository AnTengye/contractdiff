// UI store - manages UI state
import { SYNC_SCROLL } from '@/constants';
import { Store } from './Store';

type SyncScrollMode = 'percentage' | 'anchor';

interface UiState {
  syncScrollEnabled: boolean;
  syncScrollMode: SyncScrollMode;
  isSyncing: boolean;
  showPdfSection: boolean;
  showDiffSection: boolean;
  showStatsSection: boolean;
}

function getBrowserStorage(): Storage | null {
  try {
    return typeof localStorage !== 'undefined' && localStorage !== null ? localStorage : null;
  } catch {
    return null;
  }
}

export function readSyncScrollPreference(): boolean {
  const storage = getBrowserStorage();
  if (!storage || typeof storage.getItem !== 'function') {
    return false;
  }
  try {
    return storage.getItem(SYNC_SCROLL.STORAGE_KEY) === 'true';
  } catch {
    return false;
  }
}

export function writeSyncScrollPreference(enabled: boolean): void {
  const storage = getBrowserStorage();
  if (!storage || typeof storage.setItem !== 'function') {
    return;
  }
  try {
    storage.setItem(SYNC_SCROLL.STORAGE_KEY, String(enabled));
  } catch {
    // Ignore storage quota / privacy mode errors
  }
}

function createInitialState(): UiState {
  return {
    syncScrollEnabled: readSyncScrollPreference(),
    syncScrollMode: 'percentage',
    isSyncing: false,
    showPdfSection: false,
    showDiffSection: false,
    showStatsSection: false,
  };
}

export const uiStore = new Store(createInitialState());

// Selectors
export const selectSyncScrollEnabled = (state: UiState) => state.syncScrollEnabled;
export const selectSyncScrollMode = (state: UiState) => state.syncScrollMode;

// Actions
export const uiActions = {
  setSyncScrollEnabled(enabled: boolean, options: { persist?: boolean } = {}) {
    if (options.persist !== false) {
      writeSyncScrollPreference(enabled);
    }
    uiStore.setState(
      enabled
        ? { syncScrollEnabled: true }
        : { syncScrollEnabled: false, isSyncing: false }
    );
  },

  toggleSyncScroll() {
    this.setSyncScrollEnabled(!uiStore.getState().syncScrollEnabled);
  },

  setSyncScrollMode(mode: SyncScrollMode) {
    uiStore.setState({ syncScrollMode: mode });
  },

  setIsSyncing(isSyncing: boolean) {
    uiStore.setState({ isSyncing });
  },

  showResults() {
    uiStore.setState({
      showPdfSection: true,
      showDiffSection: true,
      showStatsSection: true,
    });
  },

  hideResults() {
    uiStore.setState({
      showPdfSection: false,
      showDiffSection: false,
      showStatsSection: false,
    });
  },

  reset() {
    uiStore.reset(createInitialState());
  },
};

export type { UiState, SyncScrollMode };
