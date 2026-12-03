export const API_BASE_URL = (process.env.NEXT_PUBLIC_API_BASE_URL || "http://localhost:8080").replace(/\/$/, "");

const TOKEN_KEY = "fs_token";
const USER_KEY = "fs_user_id";
const EXPIRES_KEY = "fs_expires_at";

interface GuestResponse { token: string; user_id: string; expires_at: string; }

export function getStoredUserId(): string | null {
  return typeof window === "undefined" ? null : localStorage.getItem(USER_KEY);
}

export async function getGuestToken(forceRefresh = false): Promise<string> {
  if (typeof window === "undefined") throw new Error("Guest authentication requires a browser");
  const token = localStorage.getItem(TOKEN_KEY);
  const expiresAt = Number(localStorage.getItem(EXPIRES_KEY) || 0);
  if (!forceRefresh && token && expiresAt > Date.now() + 30_000) return token;

  const response = await fetch(`${API_BASE_URL}/api/v1/auth/guest`, { method: "POST" });
  if (!response.ok) throw new Error(`Guest authentication failed (${response.status})`);
  const body = (await response.json()) as GuestResponse;
  const expires = Date.parse(body.expires_at);
  localStorage.setItem(TOKEN_KEY, body.token);
  localStorage.setItem(USER_KEY, body.user_id);
  localStorage.setItem(EXPIRES_KEY, String(Number.isNaN(expires) ? Date.now() + 3_600_000 : expires));
  return body.token;
}

export function clearGuestToken() {
  if (typeof window === "undefined") return;
  localStorage.removeItem(TOKEN_KEY);
  localStorage.removeItem(USER_KEY);
  localStorage.removeItem(EXPIRES_KEY);
}
