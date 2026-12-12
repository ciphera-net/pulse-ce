"use client";

// ── utils / foundation ────────────────────────────────────────────────
export { cn } from "./utils/cn";
export * from "./types";
export {
  getAuthErrorMessage,
  authMessageFromStatus,
  authMessageFromErrorType,
  authErrorDetail,
  AUTH_ERROR_MESSAGES,
  AUTH_ERROR_DETAILS,
  type AuthErrorType,
  type AuthErrorDetail,
} from "./utils/authErrors";
export {
  EASE_APPLE,
  DURATION_FAST,
  DURATION_BASE,
  DURATION_SLOW,
  DURATION_GENTLE,
  SPRING,
  TIMING,
} from "./motion";
export * from "./icons";

// ── primitives (shadcn-native) ────────────────────────────────────────
export { Button, buttonVariants, type ButtonProps } from "./components/ui/button";
export { Input, type InputProps } from "./components/ui/input";
export { Textarea } from "./components/ui/textarea";
export {
  Card,
  CardHeader,
  CardContent,
  CardFooter,
  CardHeading,
  CardTitle,
  CardDescription,
} from "./components/ui/card";
export {
  InputGroup,
  InputGroupAddon,
  InputGroupButton,
  InputGroupText,
  InputGroupInput,
  InputGroupTextarea,
} from "./components/ui/input-group";
export { GridPattern } from "./components/ui/grid-pattern";
export { Badge, badgeVariants, type BadgeProps } from "./components/ui/badge";

// ── settings / data primitives (0.4.0) ────────────────────────────────
export {
  Select,
  selectTriggerVariants,
  type SelectProps,
  type SelectOption,
  type SelectOptionGroup,
} from "./components/Select";
export { Checkbox, type CheckboxProps } from "./components/Checkbox";
export { Switcher, type SwitcherProps, type SwitcherOption } from "./components/Switcher";
// Alias of Switcher since 0.15.0 — kept so no consumer breaks.
export {
  SegmentedControl,
  type SegmentedControlProps,
  type SegmentedControlOption,
} from "./components/SegmentedControl";
export { Tabs, type TabsProps, type TabItem } from "./components/Tabs";
export {
  Table,
  THead,
  TBody,
  TR,
  TH,
  TD,
  type TableProps,
  type THProps,
  type TDProps,
} from "./components/Table";
export {
  RailGrid,
  RailGridTile,
  type RailGridProps,
  type RailGridTileProps,
} from "./components/RailGrid";

// ── feedback / overlay ────────────────────────────────────────────────
export { Spinner, type SpinnerProps } from "./components/Spinner";
export { LoadingOverlay, type LoadingOverlayProps } from "./components/LoadingOverlay";
export { Modal, type ModalProps } from "./components/Modal";
export { Tooltip, tooltipContentClassName, type TooltipProps } from "./components/Tooltip";
export {
  InfoTip,
  infoTipPanelClassName,
  infoTipGlyphClassName,
  type InfoTipProps,
} from "./components/InfoTip";
export { Toggle, type ToggleProps } from "./components/Toggle";
export { Banner, type BannerProps, type BannerTone } from "./components/Banner";
export { Toaster } from "./components/Toaster";
export { toast, Toast, type ToastProps } from "./components/Toast";

// ── auth UI ───────────────────────────────────────────────────────────
export { PasswordInput, type PasswordInputProps } from "./components/PasswordInput";
export { default as PasswordStrengthBar, type StrengthLevel } from "./components/PasswordStrengthBar";
export {
  KeyDerivationProgress,
  type KeyDerivationProgressProps,
} from "./components/KeyDerivationProgress";
export {
  Stepper,
  StepIndicator,
  type StepperProps,
  type StepperStep,
  type StepIndicatorProps,
} from "./components/Stepper";
export { OtpInput, type OtpInputProps } from "./components/OtpInput";
export {
  RecoveryPhraseDisplay,
  type RecoveryPhraseDisplayProps,
} from "./components/RecoveryPhraseDisplay";
export {
  AuthErrorState,
  type AuthErrorStateProps,
  type AuthErrorAction,
} from "./components/AuthErrorState";
export { default as Captcha, type CaptchaProps, type CaptchaStatus } from "./components/captcha";

// ── identity / shell ──────────────────────────────────────────────────
export { default as UserMenu } from "./components/UserMenu";
export { default as OrganizationSwitcher } from "./components/OrganizationSwitcher";
export { default as AppLauncher, type CipheraApp } from "./components/AppLauncher";
export { default as SessionExpiryWarning } from "./components/SessionExpiryWarning";

// ── layout / app shell (0.11.0) ───────────────────────────────────────
export { AppShell, type AppShellProps } from "./components/shell/AppShell";
export {
  NavRail,
  NAV_RAIL_EXPANDED_WIDTH,
  NAV_RAIL_COLLAPSED_WIDTH,
  type NavRailProps,
  type NavRailGroup,
  type NavRailItem,
} from "./components/shell/NavRail";
export { TopBar, SidebarToggle, type TopBarProps, type SidebarToggleProps } from "./components/shell/TopBar";
export { Breadcrumb, type BreadcrumbProps, type BreadcrumbItem } from "./components/shell/Breadcrumb";
export { PageHeader, type PageHeaderProps } from "./components/shell/PageHeader";
export { EntityPicker, type EntityPickerProps, type EntityPickerItem } from "./components/shell/EntityPicker";
export {
  CommandPalette,
  type CommandPaletteProps,
  type CommandPaletteGroup,
  type CommandAction,
} from "./components/shell/CommandPalette";
export {
  SidebarProvider,
  useSidebar,
  type SidebarProviderProps,
  type SidebarState,
} from "./components/shell/SidebarContext";

// ── settings ──────────────────────────────────────────────────────────
export {
  default as ProfileSettings,
  type ProfileSettingsProps,
  type Session,
} from "./components/settings/ProfileSettings";
export {
  SettingsModal,
  type SettingsModalProps,
  type SettingsSection,
  type SettingsItem,
} from "./components/settings/SettingsModal";
export {
  NotificationToggleList,
  type NotificationToggleListProps,
  type NotificationOption,
} from "./components/settings/NotificationToggleList";

// ── session hooks ─────────────────────────────────────────────────────
export { useSessionSync, type SessionSyncMessage } from "./hooks/useSessionSync";
export {
  useSessionRefresh,
  type SessionRefreshOutcome,
  type SessionRefreshResult,
} from "./hooks/useSessionRefresh";
