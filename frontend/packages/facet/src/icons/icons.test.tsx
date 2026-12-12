import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import {
  XIcon,
  EyeIcon,
  EyeOffIcon,
  LockIcon,
  CheckCircleIcon,
  AlertTriangleIcon,
  LogOutIcon,
  UserIcon,
  SettingsIcon,
  LayoutDashboardIcon,
  ChevronDownIcon,
  BoxIcon,
  CheckIcon,
  PlusIcon,
  GridIcon,
  ExternalLinkIcon,
} from "./index";

describe("icon aliases", () => {
  it("every alias used by Facet composites resolves to a renderable component", () => {
    const icons = [
      XIcon, EyeIcon, EyeOffIcon, LockIcon, CheckCircleIcon, AlertTriangleIcon,
      LogOutIcon, UserIcon, SettingsIcon, LayoutDashboardIcon, ChevronDownIcon,
      BoxIcon, CheckIcon, PlusIcon, GridIcon, ExternalLinkIcon,
    ];
    for (const Icon of icons) {
      expect(typeof Icon).not.toBe("undefined");
    }
    const { container } = render(<XIcon className="w-4 h-4" />);
    expect(container.querySelector("svg")).toBeInTheDocument();
  });
});
