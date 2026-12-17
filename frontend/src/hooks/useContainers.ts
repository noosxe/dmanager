import { Code, ConnectError } from "@connectrpc/connect";
import { useCallback, useEffect, useRef, useState } from "react";

import { containerClient } from "../client";
import { useToast } from "../context/ToastContext";

export interface Container {
  id: string;
  name: string;
  image: string;
  imageId: string;
  state: string;
  autoUpdate: boolean;
  updateAvailable: boolean;
  latestImageDigest: string;
  lastCheckedAt: string;
  lastUpdatedAt: string;
  externallyManaged: boolean;
  managedBy: string;
}

interface ProtoContainer {
  id?: string;
  name?: string;
  image?: string;
  imageId?: string;
  state?: string;
  autoUpdate?: boolean;
  updateAvailable?: boolean;
  latestImageDigest?: string;
  lastCheckedAt?: string;
  lastUpdatedAt?: string;
  externallyManaged?: boolean;
  managedBy?: string;
}

// Delay before re-subscribing after the server ended the stream cleanly
// (slow-client cutoff, resync after a Docker reconnect).
const STREAM_CLEAN_END_DELAY_MS = 1000;
// First delay after a stream error; doubles per consecutive failure.
const STREAM_ERROR_DELAY_MS = 2000;
const STREAM_MAX_DELAY_MS = 30000;
// An expired session cannot be fixed by retrying, so wait the longest.
const STREAM_UNAUTHENTICATED_DELAY_MS = STREAM_MAX_DELAY_MS;
// How long a deleted container stays listed, so that a replacement with the
// same name (an upgrade) can take its place without the list jumping.
const DELETE_DELAY_MS = 300;

export function useContainers() {
  const [containers, setContainers] = useState<Container[]>([]);
  const [isLoading, setIsLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [actionLoading, setActionLoading] = useState<Record<string, string>>({}); // { containerId: actionType }

  const toast = useToast();
  const isMounted = useRef(true);
  const pendingDeletes = useRef<Record<string, number>>({}); // { containerId: timeoutId }
  const containersRef = useRef<Container[]>([]);

  useEffect(() => {
    containersRef.current = containers;
  }, [containers]);

  const getContainerName = useCallback((id: string) => {
    const c = containersRef.current.find((item) => item.id === id);
    return c ? c.name : id;
  }, []);

  // Map Protobuf message fields safely to camelCase local state format
  const mapProtoContainer = useCallback((c: ProtoContainer): Container => {
    return {
      id: c.id || "",
      name: c.name || "",
      image: c.image || "",
      imageId: c.imageId || "",
      state: c.state || "",
      autoUpdate: !!c.autoUpdate,
      updateAvailable: !!c.updateAvailable,
      latestImageDigest: c.latestImageDigest || "",
      lastCheckedAt: c.lastCheckedAt || "",
      lastUpdatedAt: c.lastUpdatedAt || "",
      externallyManaged: c.externallyManaged ?? false,
      managedBy: c.managedBy || "",
    };
  }, []);

  // Fetch initial list of containers
  const fetchContainers = useCallback(async () => {
    try {
      const response = await containerClient.listContainers({});
      if (isMounted.current) {
        const items = (response.containers || []).map(mapProtoContainer);
        setContainers(items);
        setError(null);
      }
    } catch (err: unknown) {
      console.error("Failed to load initial containers:", err);
      if (isMounted.current) {
        setError("Unable to connect to the Docker monitor backend.");
      }
    } finally {
      if (isMounted.current) {
        setIsLoading(false);
      }
    }
  }, [mapProtoContainer]);

  // Hook actions
  const startContainer = useCallback(
    async (id: string) => {
      const name = getContainerName(id);
      toast.info(`Starting container "${name}"...`);
      setActionLoading((prev) => ({ ...prev, [id]: "starting" }));
      try {
        await containerClient.startContainer({ id });
        toast.success(`Container "${name}" started successfully.`);
      } catch (err: unknown) {
        console.error("Start container failed:", err);
        const msg = err instanceof Error ? err.message : "Failed to start container";
        toast.error(`Failed to start container "${name}": ${msg}`);
      } finally {
        setActionLoading((prev) => {
          const next = { ...prev };
          delete next[id];
          return next;
        });
      }
    },
    [getContainerName, toast],
  );

  const stopContainer = useCallback(
    async (id: string) => {
      const name = getContainerName(id);
      toast.info(`Stopping container "${name}"...`);
      setActionLoading((prev) => ({ ...prev, [id]: "stopping" }));
      try {
        await containerClient.stopContainer({ id });
        toast.success(`Container "${name}" stopped successfully.`);
      } catch (err: unknown) {
        console.error("Stop container failed:", err);
        const msg = err instanceof Error ? err.message : "Failed to stop container";
        toast.error(`Failed to stop container "${name}": ${msg}`);
      } finally {
        setActionLoading((prev) => {
          const next = { ...prev };
          delete next[id];
          return next;
        });
      }
    },
    [getContainerName, toast],
  );

  const upgradeContainer = useCallback(
    async (id: string) => {
      const name = getContainerName(id);
      toast.info(`Upgrading container "${name}" (pulling image & re-creating)...`, 15000);
      setActionLoading((prev) => ({ ...prev, [id]: "upgrading" }));
      try {
        const res = await containerClient.upgradeContainer({ id });
        if (res.previousImageId === res.currentImageId) {
          // The pull brought nothing new: the server did not recreate it.
          toast.success(`Container "${name}" is already up to date.`);
        } else {
          toast.success(`Container "${name}" upgraded successfully.`);
        }
      } catch (err: unknown) {
        console.error("Upgrade container failed:", err);
        const msg = err instanceof Error ? err.message : "Failed to upgrade container";
        toast.error(`Failed to upgrade container "${name}": ${msg}`);
      } finally {
        setActionLoading((prev) => {
          const next = { ...prev };
          delete next[id];
          return next;
        });
      }
    },
    [getContainerName, toast],
  );

  const setContainerAutoUpdate = useCallback(
    async (id: string, autoUpdate: boolean) => {
      const name = getContainerName(id);
      setActionLoading((prev) => ({ ...prev, [id]: "toggling" }));
      try {
        await containerClient.setContainerAutoUpdate({ id, autoUpdate });
        toast.success(
          `Automatic updates ${autoUpdate ? "enabled" : "disabled"} for container "${name}".`,
        );
      } catch (err: unknown) {
        console.error("Set auto-update failed:", err);
        const msg = err instanceof Error ? err.message : "Failed to update auto-update setting";
        toast.error(`Failed to update auto-update for container "${name}": ${msg}`);
      } finally {
        setActionLoading((prev) => {
          const next = { ...prev };
          delete next[id];
          return next;
        });
      }
    },
    [getContainerName, toast],
  );

  const checkContainerUpdates = useCallback(
    async (id: string) => {
      const name = getContainerName(id);
      toast.info(`Checking updates for container "${name}"...`);
      setActionLoading((prev) => ({ ...prev, [id]: "checking" }));
      try {
        const resp = await containerClient.checkContainerUpdates({ id });
        if (resp.updateAvailable) {
          toast.success(`Check complete for "${name}": A new update is available!`);
        } else {
          toast.info(`Check complete for "${name}": Image is already up to date.`);
        }
      } catch (err: unknown) {
        console.error("Check updates failed:", err);
        const msg = err instanceof Error ? err.message : "Failed to check updates";
        toast.error(`Failed to check updates for container "${name}": ${msg}`);
      } finally {
        setActionLoading((prev) => {
          const next = { ...prev };
          delete next[id];
          return next;
        });
      }
    },
    [getContainerName, toast],
  );

  // Set up real-time stream subscription with automatic reconnection
  useEffect(() => {
    isMounted.current = true;
    const abortController = new AbortController();

    // Resolves after ms, or immediately when the hook unmounts.
    const sleep = (ms: number) =>
      new Promise<void>((resolve) => {
        const timer = setTimeout(resolve, ms);
        abortController.signal.addEventListener(
          "abort",
          () => {
            clearTimeout(timer);
            resolve();
          },
          { once: true },
        );
      });

    const applyEvent = (response: {
      action: string;
      containerId: string;
      container?: ProtoContainer;
    }) => {
      const action = response.action;
      const containerId = response.containerId;
      const protoContainer = response.container;

      // Timers are handled outside the state updaters, which must stay pure.
      if (action === "delete") {
        // A delete is final: nothing cancels it once scheduled.
        if (containerId in pendingDeletes.current) return;
        pendingDeletes.current[containerId] = window.setTimeout(() => {
          delete pendingDeletes.current[containerId];
          setContainers((prev) => prev.filter((c) => c.id !== containerId));
        }, DELETE_DELAY_MS);
        return;
      }
      if (action === "save" && protoContainer) {
        const mapped = mapProtoContainer(protoContainer);
        const beingRemoved = new Set(Object.keys(pendingDeletes.current));
        setContainers((prev) => {
          let idx = prev.findIndex((c) => c.id === mapped.id);
          // A new container takes over the place of a same-named one only if
          // that one is going away. Its delete timer then finds nothing to do.
          if (idx < 0) {
            idx = prev.findIndex((c) => c.name === mapped.name && beingRemoved.has(c.id));
          }
          if (idx >= 0) {
            const updated = [...prev];
            updated[idx] = mapped;
            return updated;
          }
          return [...prev, mapped];
        });
      }
    };

    const startStreamSubscription = async () => {
      let failures = 0;
      while (isMounted.current) {
        let delayMs = STREAM_CLEAN_END_DELAY_MS;
        try {
          // The stream carries live events only, so every (re)subscribe also
          // refetches the list to pick up changes made while disconnected.
          // Subscribe first (next() sends the request) and apply events only
          // after the refetch, so nothing falls between the two.
          const stream = containerClient.streamContainers({}, { signal: abortController.signal });
          const iterator = stream[Symbol.asyncIterator]();
          let next = iterator.next();
          // next is awaited only after the refetch; avoid an unhandled-rejection
          // report if the stream fails meanwhile (the later await still throws).
          next.catch(() => {});
          await fetchContainers();

          for (;;) {
            const result = await next;
            if (result.done || !isMounted.current) break;
            failures = 0;
            applyEvent(result.value);
            next = iterator.next();
          }
        } catch (err: unknown) {
          if (abortController.signal.aborted) {
            break;
          }
          failures += 1;
          // Session expiry is handled elsewhere; just don't hammer the backend.
          delayMs =
            err instanceof ConnectError && err.code === Code.Unauthenticated
              ? STREAM_UNAUTHENTICATED_DELAY_MS
              : Math.min(STREAM_ERROR_DELAY_MS * 2 ** (failures - 1), STREAM_MAX_DELAY_MS);
          console.error(
            `Containers stream connection failed, reconnecting in ${delayMs}ms...`,
            err,
          );
        }
        if (!isMounted.current) break;
        await sleep(delayMs);
      }
    };

    startStreamSubscription();

    return () => {
      isMounted.current = false;
      abortController.abort();
      // Clear all pending delete timeouts on unmount
      Object.values(pendingDeletes.current).forEach((timeoutId) => window.clearTimeout(timeoutId));
      pendingDeletes.current = {};
    };
  }, [fetchContainers, mapProtoContainer]);

  return {
    containers,
    isLoading,
    error,
    actionLoading,
    refetch: fetchContainers,
    startContainer,
    stopContainer,
    upgradeContainer,
    setContainerAutoUpdate,
    checkContainerUpdates,
  };
}
