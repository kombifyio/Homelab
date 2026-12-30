import {
  getServerBackupInventory,
  type ServerBackupInventoryServer,
} from "#lib/api/stacks.js";

export function createBackupInventory(getServerId: () => string | undefined) {
  let backupInventory = $state<ServerBackupInventoryServer | null>(null);
  let backupInventoryRequest = 0;

  $effect(() => {
    const id = getServerId();
    const req = ++backupInventoryRequest;
    if (!id) {
      backupInventory = null;
      return;
    }
    const controller = new AbortController();
    void getServerBackupInventory(id, controller.signal).then(
      (entry) => {
        if (req !== backupInventoryRequest) return;
        backupInventory = entry;
      },
      () => {
        if (req !== backupInventoryRequest) return;
        backupInventory = null;
      },
    );
    return () => {
      backupInventoryRequest++;
      controller.abort();
    };
  });

  function refresh() {
    const id = getServerId();
    if (id) {
      const req = ++backupInventoryRequest;
      void getServerBackupInventory(id).then(
        (entry) => {
          if (req === backupInventoryRequest) backupInventory = entry;
        },
        () => {},
      );
    }
  }

  return {
    get current() {
      return backupInventory;
    },
    refresh,
  };
}
