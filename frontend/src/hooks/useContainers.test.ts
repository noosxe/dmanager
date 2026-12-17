import { Code, ConnectError } from "@connectrpc/connect";
import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { useContainers } from "./useContainers";

const { containerClient, toast } = vi.hoisted(() => ({
  containerClient: {
    listContainers: vi.fn(),
    streamContainers: vi.fn(),
    upgradeContainer: vi.fn(),
  },
  toast: { info: vi.fn(), success: vi.fn(), error: vi.fn() },
}));

vi.mock("../client", () => ({ containerClient }));
vi.mock("../context/ToastContext", () => ({
  useToast: () => toast,
}));

const listResponse = (...names: string[]) => ({
  containers: names.map((name) => ({ id: `id-${name}`, name })),
});

// A stream that ends cleanly right away.
const endedStream = () => ({
  async *[Symbol.asyncIterator]() {},
});

const failingStream = (err: Error) => ({
  // eslint-disable-next-line require-yield
  async *[Symbol.asyncIterator]() {
    throw err;
  },
});

const tick = (ms: number) =>
  act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });

describe("useContainers stream", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.spyOn(console, "error").mockImplementation(() => {});
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.clearAllMocks();
  });

  it("refetches the list on every (re)subscribe and waits after a clean end", async () => {
    containerClient.listContainers
      .mockResolvedValueOnce(listResponse("a"))
      .mockResolvedValue(listResponse("a", "b"));
    containerClient.streamContainers.mockImplementation(endedStream);

    const { result, unmount } = renderHook(() => useContainers());
    await tick(0);

    expect(containerClient.streamContainers).toHaveBeenCalledTimes(1);
    expect(containerClient.listContainers).toHaveBeenCalledTimes(1);
    expect(result.current.containers.map((c) => c.name)).toEqual(["a"]);

    // No immediate re-subscribe after a clean end.
    await tick(900);
    expect(containerClient.streamContainers).toHaveBeenCalledTimes(1);

    await tick(200);
    expect(containerClient.streamContainers).toHaveBeenCalledTimes(2);
    expect(containerClient.listContainers).toHaveBeenCalledTimes(2);
    expect(result.current.containers.map((c) => c.name)).toEqual(["a", "b"]);

    unmount();
  });

  it("does not retry tightly on Unauthenticated", async () => {
    containerClient.listContainers.mockResolvedValue(listResponse());
    containerClient.streamContainers.mockImplementation(() =>
      failingStream(new ConnectError("expired", Code.Unauthenticated)),
    );

    const { unmount } = renderHook(() => useContainers());
    await tick(0);
    expect(containerClient.streamContainers).toHaveBeenCalledTimes(1);

    await tick(20000);
    expect(containerClient.streamContainers).toHaveBeenCalledTimes(1);

    unmount();
  });

  it("backs off between failures and stops after unmount", async () => {
    containerClient.listContainers.mockResolvedValue(listResponse());
    containerClient.streamContainers.mockImplementation(() =>
      failingStream(new ConnectError("down", Code.Unavailable)),
    );

    const { unmount } = renderHook(() => useContainers());
    await tick(0);
    expect(containerClient.streamContainers).toHaveBeenCalledTimes(1);
    await tick(2000);
    expect(containerClient.streamContainers).toHaveBeenCalledTimes(2);
    await tick(3900);
    expect(containerClient.streamContainers).toHaveBeenCalledTimes(2);
    await tick(200);
    expect(containerClient.streamContainers).toHaveBeenCalledTimes(3);

    unmount();
    await tick(60000);
    expect(containerClient.streamContainers).toHaveBeenCalledTimes(3);
  });
});

// A stream the test feeds by hand; it stays open until unmount.
const liveStream = () => {
  const queue: unknown[] = [];
  let wake = () => {};
  return {
    push(message: unknown) {
      queue.push(message);
      wake();
    },
    async *[Symbol.asyncIterator]() {
      for (;;) {
        const next = queue.shift();
        if (next) yield next;
        else await new Promise<void>((resolve) => (wake = resolve));
      }
    },
  };
};

const save = (id: string, name: string, state = "running") => ({
  action: "save",
  containerId: id,
  container: { id, name, state },
});

const remove = (id: string) => ({ action: "delete", containerId: id });

describe("useContainers events", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.clearAllMocks();
  });

  const setup = async (...initial: [id: string, name: string][]) => {
    containerClient.listContainers.mockResolvedValue({
      containers: initial.map(([id, name]) => ({ id, name, state: "running" })),
    });
    const stream = liveStream();
    containerClient.streamContainers.mockReturnValue(stream);
    const hook = renderHook(() => useContainers());
    await tick(0);

    return {
      ...hook,
      emit: async (...messages: unknown[]) => {
        for (const message of messages) {
          stream.push(message);
          await tick(1);
        }
      },
      list: () => hook.result.current.containers.map((c) => `${c.id} ${c.name} ${c.state}`),
    };
  };

  it("drops the old card on an external recreate (Compose order)", async () => {
    const h = await setup(["A", "compar"], ["Z", "other"]);

    await h.emit(
      save("B", "A_compar", "created"),
      save("A", "compar", "exited"),
      save("A", "compar", "removing"),
      remove("A"),
      save("B", "compar", "created"),
      save("B", "compar"),
    );
    await tick(1000);

    expect(h.list()).toEqual(["Z other running", "B compar running"]);
    h.unmount();
  });

  it("drops the old card when the new one is first saved within the delay", async () => {
    const h = await setup(["A", "compar"], ["Z", "other"]);

    await h.emit(save("A", "compar", "removing"), remove("A"), save("B", "A_compar", "created"));
    await h.emit(save("B", "compar"));
    await tick(1000);

    expect(h.list()).toEqual(["Z other running", "B compar running"]);
    h.unmount();
  });

  it("keeps the delete when another same-named container is already listed", async () => {
    const h = await setup(["A", "compar"], ["B", "compar"]);

    await h.emit(remove("A"), save("B", "compar"));
    await tick(1000);

    expect(h.list()).toEqual(["B compar running"]);
    h.unmount();
  });

  it("swaps a replacement in place after a delete (upgrade)", async () => {
    const h = await setup(["X", "first"], ["A", "compar"], ["Z", "last"]);

    await h.emit(remove("A"));
    expect(h.list()).toHaveLength(3);
    await h.emit(save("B", "compar"));
    expect(h.list()).toEqual(["X first running", "B compar running", "Z last running"]);

    await tick(1000);
    expect(h.list()).toEqual(["X first running", "B compar running", "Z last running"]);
    h.unmount();
  });

  it("handles an upgrade that renames the old container aside first", async () => {
    const h = await setup(["A", "compar"]);

    await h.emit(
      save("A", "compar-old", "exited"),
      save("B", "compar", "created"),
      save("B", "compar"),
      remove("A"),
      // The server repeats the delete and save once the upgrade is done.
      remove("A"),
      save("B", "compar"),
    );
    await tick(1000);

    expect(h.list()).toEqual(["B compar running"]);
    h.unmount();
  });

  it("does not take over a same-named card that is not being removed", async () => {
    const h = await setup(["A", "compar"]);

    await h.emit(save("B", "compar"));

    expect(h.list()).toEqual(["A compar running", "B compar running"]);
    h.unmount();
  });

  it("removes a deleted container", async () => {
    const h = await setup(["A", "compar"], ["Z", "other"]);

    await h.emit(remove("A"));
    await tick(300);

    expect(h.list()).toEqual(["Z other running"]);
    h.unmount();
  });

  it("never duplicates a container on repeated saves", async () => {
    const h = await setup(["A", "compar"]);

    await h.emit(
      save("A", "compar", "exited"),
      save("A", "renamed"),
      save("B", "new", "created"),
      save("B", "new"),
      save("B", "new"),
    );

    expect(h.list()).toEqual(["A renamed running", "B new running"]);
    h.unmount();
  });
});

describe("useContainers upgrade toast", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    containerClient.listContainers.mockResolvedValue(listResponse("a"));
    containerClient.streamContainers.mockImplementation(endedStream);
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.clearAllMocks();
  });

  const upgrade = async (response: { previousImageId: string; currentImageId: string }) => {
    containerClient.upgradeContainer.mockResolvedValue({ id: "id-a", ...response });
    const { result, unmount } = renderHook(() => useContainers());
    await tick(0);
    await act(async () => {
      await result.current.upgradeContainer("id-a");
    });
    unmount();
  };

  it("reports an upgrade that replaced the image", async () => {
    await upgrade({ previousImageId: "sha256:old", currentImageId: "sha256:new" });
    expect(toast.success).toHaveBeenCalledWith('Container "a" upgraded successfully.');
  });

  it("reports a no-op upgrade as already up to date", async () => {
    await upgrade({ previousImageId: "sha256:same", currentImageId: "sha256:same" });
    expect(toast.success).toHaveBeenCalledWith('Container "a" is already up to date.');
  });
});
