import React from 'react';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, it, expect, vi } from 'vitest';
import { PasswordInput } from './PasswordInput';

describe('PasswordInput', () => {
  it('renders without crashing', () => {
    render(<PasswordInput placeholder="Enter password" />);
    expect(screen.getByPlaceholderText('Enter password')).toBeInTheDocument();
  });

  it('renders label and (Required) marker with correct classes', () => {
    render(<PasswordInput label="Password" required placeholder="pw" />);
    expect(screen.getByText('Password')).toBeInTheDocument();
    const marker = screen.getByText('(Required)');
    expect(marker).toBeInTheDocument();
    expect(marker.className).toContain('text-brand-orange');
  });

  it('label uses dark-only text class (no light/dark dual)', () => {
    render(<PasswordInput label="Password" placeholder="pw" />);
    const label = screen.getByText('Password').closest('label');
    expect(label?.className).toContain('text-neutral-300');
    expect(label?.className).not.toContain('text-neutral-700');
    expect(label?.className).not.toContain('dark:text-neutral-300');
  });

  it('toggle button has rounded-none and no rounded-md', () => {
    const { container } = render(<PasswordInput placeholder="pw" />);
    const btn = container.querySelector('button[type="button"]');
    expect(btn).not.toBeNull();
    expect(btn?.className).toContain('rounded-none');
    expect(btn?.className).not.toContain('rounded-md');
  });

  it('no backdrop-blur in rendered HTML', () => {
    const { container } = render(<PasswordInput placeholder="pw" />);
    expect(container.innerHTML).not.toContain('backdrop-blur');
  });

  it('toggles input type between password and text on button click', async () => {
    const user = userEvent.setup();
    render(<PasswordInput placeholder="pw" />);
    const input = screen.getByPlaceholderText('pw');
    expect(input).toHaveAttribute('type', 'password');
    const btn = screen.getByRole('button');
    await user.click(btn);
    expect(input).toHaveAttribute('type', 'text');
    await user.click(btn);
    expect(input).toHaveAttribute('type', 'password');
  });

  it('renders error message with text-destructive', () => {
    render(<PasswordInput placeholder="pw" error="Too short" />);
    const errEl = screen.getByText('Too short');
    expect(errEl.tagName).toBe('P');
    expect(errEl.className).toContain('text-destructive');
  });

  it('forwards ref to the underlying input element', () => {
    const ref = React.createRef<HTMLInputElement>();
    render(<PasswordInput ref={ref} placeholder="pw" />);
    expect(ref.current).not.toBeNull();
    expect(ref.current?.tagName).toBe('INPUT');
  });

  it('passes additional props through to Input', () => {
    const onChange = vi.fn();
    render(<PasswordInput placeholder="pw" onChange={onChange} />);
    expect(screen.getByPlaceholderText('pw')).toBeInTheDocument();
  });
});
