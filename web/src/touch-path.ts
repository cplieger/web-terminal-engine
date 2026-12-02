// Android's TOUCH_SLOP (8dp): finger travel under it is still a press, not a drag.
// https://cs.android.com/android/platform/superproject/+/main:frameworks/base/core/java/android/view/ViewConfiguration.java
export const TOUCH_SLOP_PX = 8;

const PATH_EVENTS = ["touchmove", "touchend", "touchcancel"] as const;

/**
 * Whether `t` is a DOM node, in any realm: a node from a same-origin iframe's
 * document fails this window's `instanceof Node`.
 */
export function isNode(t: EventTarget | null): t is Node {
  return t !== null && typeof (t as Partial<Node>).nodeType === "number";
}

/**
 * Each contact's own path, from its target up to the element, listening until
 * that contact is let go. A touch's events target its start node
 * (https://w3c.github.io/touch-events/#the-touchend-event) and the renderer
 * rebuilds rows in place; a detached node's events never reach its old
 * ancestors (https://dom.spec.whatwg.org/#concept-event-dispatch).
 */
export interface ContactPaths {
  /** Listens on every node from `target` up to, not including, `stop`. */
  listen(id: number, target: EventTarget | null, stop: Node): void;
  /** Removes the listeners `id` added, except on nodes another contact still listens on. */
  unlisten(id: number): void;
  /** The last listened node on `e`'s path: the one place to judge a move after every listener on that path ran. */
  lastOn(e: Event): EventTarget | undefined;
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
      for (let n = isNode(target) ? target : null; n !== null && n !== stop; n = n.parentNode) {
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
    lastOn(e) {
      let last: EventTarget | undefined;
      for (const node of e.composedPath()) {
        if (isNode(node) && holders.has(node)) {
          last = node;
        }
      }
      return last;
    },
    release() {
      for (const id of [...byContact.keys()]) {
        unlisten(id);
      }
    },
  };
}
