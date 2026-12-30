import { describe, expect, it } from "vite-plus/test";
import { sanitizeAuthReturnTo, withAuthReturnTo } from "./login-experience";

describe("resolveLoginExperience", () => {
  it("rejects unsafe re-auth return targets", () => {
    expect(sanitizeAuthReturnTo("https://evil.example/path")).toBe(
      "/dashboard",
    );
    expect(sanitizeAuthReturnTo("//evil.example/path")).toBe("/dashboard");
    expect(sanitizeAuthReturnTo("/login?manual=1")).toBe("/dashboard");
  });
});

describe("the page a sign-in returns to", () => {
  it("is never another origin and adds nothing for the dashboard", () => {
    for (const bad of ["/..//evil.example/x", "//evil.example", "/login", ""])
      expect(sanitizeAuthReturnTo(bad)).toBe("/dashboard");
    expect(withAuthReturnTo("/login", "/dashboard")).toBe("/login");
  });
});
