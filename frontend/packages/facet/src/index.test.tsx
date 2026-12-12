import { describe, it, expect } from "vitest";
import * as facet from "./index";

describe("@ciphera-net/facet public surface", () => {
  it("exports every runtime symbol id-frontend imports + Facet additions", () => {
    const expected = [
      // primitives
      "Button", "buttonVariants", "Input", "Textarea", "Card", "CardHeader",
      "CardContent", "CardFooter", "CardTitle", "CardDescription", "InputGroup",
      "InputGroupAddon", "InputGroupButton", "InputGroupInput", "GridPattern",
      // settings / data primitives (0.4.0)
      "Select", "selectTriggerVariants", "Checkbox", "SegmentedControl", "Tabs",
      "Table", "THead", "TBody", "TR", "TH", "TD", "RailGrid", "RailGridTile",
      // feedback / overlay
      "Spinner", "LoadingOverlay", "Modal", "Toggle", "Banner", "Toaster", "toast", "Toast",
      // auth
      "PasswordInput", "PasswordStrengthBar", "KeyDerivationProgress", "Stepper",
      "StepIndicator", "OtpInput", "Captcha",
      // identity / shell
      "UserMenu", "OrganizationSwitcher", "AppLauncher", "SessionExpiryWarning",
      // settings
      "ProfileSettings", "SettingsModal", "NotificationToggleList",
      // hooks + utils + motion + icons
      "useSessionSync", "useSessionRefresh", "cn", "getAuthErrorMessage",
      "EASE_APPLE", "SPRING", "XIcon", "LockIcon",
    ];
    for (const name of expected) {
      expect(facet[name as keyof typeof facet], `missing export: ${name}`).toBeDefined();
    }
  });
});
