// Android's TOUCH_SLOP (8dp): finger travel under it is still a press, not a drag.
// https://cs.android.com/android/platform/superproject/+/main:frameworks/base/core/java/android/view/ViewConfiguration.java
export const TOUCH_SLOP_PX = 8;

const PATH_EVENTS = ["touchmove", "touchend", "touchcancel"] as const;

/**
 * The nodes one touch's later events can target. A touch's events target its
 * start node (https://w3c.github.io/touch-events/#the-touchend-event) and the
 * renderer rebuilds rows in place; a detached node's events never reach its old
 * ancestors (https://dom.spec.whatwg.org/#concept-event-dispatch), so each node
 * of the start event's path listens too.
 */
export interface TouchPath {
  /** Listens on every node of `e`'s path before `stop`, skipping nodes already followed. */
  follow(e: TouchEvent, stop: EventTarget): void;
  /** The last followed node on `e`'s path: the one place to judge a move after every followed listener ran. */
  lastOn(e: Event): EventTarget | undefined;
  /** Removes every listener `follow` added. */
  release(): void;
}

/** Creates an empty path whose nodes call `listener` for a touch's move, end and cancel. */
export function createTouchPath(
  listener: (e: Event) => void,
  options: AddEventListenerOptions,
): TouchPath {
  const nodes = new Set<EventTarget>();
  return {
    follow(e, stop) {
      for (const node of e.composedPath()) {
        if (node === stop) {
          break;
        }
        if (!nodes.has(node)) {
          for (const type of PATH_EVENTS) {
            node.addEventListener(type, listener, options);
          }
          nodes.add(node);
        }
      }
    },
    lastOn(e) {
      let last: EventTarget | undefined;
      for (const node of e.composedPath()) {
        if (nodes.has(node)) {
          last = node;
        }
      }
      return last;
    },
    release() {
      for (const node of nodes) {
        for (const type of PATH_EVENTS) {
          node.removeEventListener(type, listener, options);
        }
      }
      nodes.clear();
    },
  };
}

/** Each contact's own path, from its target up to the element, listening until that contact is let go. */
export interface ContactPaths {
  /** Listens on every node from `target` up to, not including, `stop`. */
  listen(id: number, target: EventTarget | null, stop: Node): void;
  /** Removes the listeners `id` added, except on nodes another contact still listens on. */
  unlisten(id: number): void;
  /** Removes every listener. */
  release(): void;
}

/**
 * Creates per-contact paths whose nodes call `listener` for a touch's move, end
 * and cancel. Contacts of one batched touchstart can start on different nodes,
 * so each walks its own target's ancestors instead of the event's path.
 */
export function createContactPaths(
  listener: (e: Event) => void,
  options: AddEventListenerOptions,
): ContactPaths {
  const byContact = new Map<number, readonly Node[]>();
  const holders = new Map<Node, number>();
  function unlisten(id: number): void {
    for (const node of byContact.get(id) ?? []) {
      const left = (holders.get(node) ?? 1) - 1;
      if (left > 0) {
        holders.set(node, left);
        continue;
      }
      holders.delete(node);
      for (const type of PATH_EVENTS) {
        node.removeEventListener(type, listener, options);
      }
    }
    byContact.delete(id);
  }
  return {
    listen(id, target, stop) {
      unlisten(id);
      const nodes: Node[] = [];
      for (
        let n = target instanceof Node ? target : null;
        n !== null && n !== stop;
        n = n.parentNode
      ) {
        nodes.push(n);
        const held = holders.get(n) ?? 0;
        if (held === 0) {
          for (const type of PATH_EVENTS) {
            n.addEventListener(type, listener, options);
          }
        }
        holders.set(n, held + 1);
      }
      byContact.set(id, nodes);
    },
    unlisten,
    release() {
      for (const id of [...byContact.keys()]) {
        unlisten(id);
      }
    },
  };
}
