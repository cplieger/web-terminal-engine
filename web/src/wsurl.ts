import { WS_PATH } from "./routes.js";

/**
 * Builds a session's WebSocket URL from the page's `location.protocol` and
 * `location.host`: `https:` selects `wss:`, any other protocol `ws:`. `path`
 * defaults to WS_PATH and gains a leading "/" when it lacks one.
 */
export function wsURL(pageProtocol: string, pageHost: string, path = WS_PATH): string {
  const wsProto = pageProtocol === "https:" ? "wss:" : "ws:";
  const normalizedPath = path.startsWith("/") ? path : `/${path}`;
  return `${wsProto}//${pageHost}${normalizedPath}`;
}
