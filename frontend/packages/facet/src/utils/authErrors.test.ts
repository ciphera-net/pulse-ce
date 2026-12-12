import { describe, it, expect } from "vitest";
import {
  getAuthErrorMessage,
  authMessageFromStatus,
  authMessageFromErrorType,
  AUTH_ERROR_MESSAGES,
} from "./authErrors";

describe("authErrors", () => {
  it("maps HTTP status codes to messages", () => {
    expect(authMessageFromStatus(401)).toBe(AUTH_ERROR_MESSAGES.SESSION_EXPIRED);
    expect(authMessageFromStatus(403)).toBe(AUTH_ERROR_MESSAGES.INVALID_CREDENTIALS);
    expect(authMessageFromStatus(429)).toBe(AUTH_ERROR_MESSAGES.RATE_LIMITED);
    expect(authMessageFromStatus(500)).toBe(AUTH_ERROR_MESSAGES.GENERIC);
  });
  it("maps error-type unions", () => {
    expect(authMessageFromErrorType("network")).toBe(AUTH_ERROR_MESSAGES.NETWORK);
    expect(authMessageFromErrorType("expired")).toBe(AUTH_ERROR_MESSAGES.SESSION_EXPIRED);
  });
  it("infers from thrown shapes", () => {
    expect(getAuthErrorMessage({ status: 401 })).toBe(AUTH_ERROR_MESSAGES.SESSION_EXPIRED);
    expect(getAuthErrorMessage({ name: "AbortError" })).toBe(AUTH_ERROR_MESSAGES.NETWORK);
    expect(getAuthErrorMessage(null)).toBe(AUTH_ERROR_MESSAGES.GENERIC);
  });
});
