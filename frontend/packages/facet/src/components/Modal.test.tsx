import React from 'react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { Modal } from './Modal';

describe('Modal', () => {
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
  });
  afterEach(() => {
    vi.useRealTimers();
    document.body.style.overflow = '';
  });

  it('renders nothing when closed', () => {
    render(
      <Modal isOpen={false} onClose={vi.fn()}>
        <p>content</p>
      </Modal>
    );
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('renders dialog and title when open', () => {
    render(
      <Modal isOpen onClose={vi.fn()} title="Hello">
        <p>body</p>
      </Modal>
    );
    expect(screen.getByRole('dialog')).toBeInTheDocument();
    expect(screen.getByText('Hello')).toBeInTheDocument();
    expect(screen.getByText('body')).toBeInTheDocument();
  });

  it('names the dialog by its title, a string or a node, both in the same h3', () => {
    const { unmount } = render(
      <Modal isOpen onClose={vi.fn()} title="Delete site">
        <p>body</p>
      </Modal>
    );
    expect(screen.getByRole('dialog', { name: 'Delete site' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { level: 3, name: 'Delete site' })).toBeInTheDocument();
    unmount();

    // An icon and words: before 0.25.3 a node rendered bare, unstyled and unnamed.
    render(
      <Modal
        isOpen
        onClose={vi.fn()}
        title={
          <span className="flex items-center gap-2">
            <svg aria-hidden="true" data-testid="title-icon" />
            Reset data for example.com?
          </span>
        }
      >
        <p>body</p>
      </Modal>
    );
    const heading = screen.getByRole('heading', { level: 3, name: 'Reset data for example.com?' });
    expect(heading.className).toContain('text-lg');
    expect(heading.className).toContain('font-semibold');
    expect(heading).toContainElement(screen.getByTestId('title-icon'));
    expect(screen.getByRole('dialog', { name: 'Reset data for example.com?' })).toBeInTheDocument();
  });

  it('a dialog with no title has no labelledby pointing nowhere', () => {
    render(
      <Modal isOpen onClose={vi.fn()}>
        <p>body</p>
      </Modal>
    );
    expect(screen.getByRole('dialog').hasAttribute('aria-labelledby')).toBe(false);
  });

  it('panel is sharp glass on a layer of its own, no rounded-xl or rounded-lg', () => {
    render(
      <Modal isOpen onClose={vi.fn()} title="Sharp">
        <span>inner</span>
      </Modal>
    );
    const dialog = screen.getByRole('dialog');
    expect(dialog.className).toContain('rounded-none');
    expect(dialog.className).not.toMatch(/rounded-xl|rounded-lg|rounded-md/);
    // The fill and the blur sit on ::before (facet.css, .facet-glass-layer), so a
    // fixed child of the app's still resolves against the viewport; the panel is
    // positioned and a stacking context so the layer sits behind its content.
    expect(dialog.className).toContain('facet-glass-layer');
    expect(dialog.className).toMatch(/(^|\s)relative(\s|$)/);
    expect(dialog.className).toMatch(/(^|\s)z-0(\s|$)/);
    expect(dialog.className).not.toMatch(/(^|\s)(bg|shadow|backdrop)-|border-border/);
  });

  it('backdrop has no backdrop-blur class', () => {
    const { container } = render(
      <Modal isOpen onClose={vi.fn()}>
        <span>x</span>
      </Modal>
    );
    const backdrop = container.querySelector('.fixed.inset-0.bg-black\\/60');
    expect(backdrop).toBeInTheDocument();
    expect(container.innerHTML).not.toContain('backdrop-blur');
  });

  it('close button has rounded-none', () => {
    render(
      <Modal isOpen onClose={vi.fn()} showCloseButton>
        <span>x</span>
      </Modal>
    );
    const btn = screen.getByRole('button');
    expect(btn.className).toContain('rounded-none');
    expect(btn.className).not.toContain('rounded-md');
  });

  it('calls onClose when close button is clicked', async () => {
    const onClose = vi.fn();
    render(
      <Modal isOpen onClose={onClose} showCloseButton>
        <span>x</span>
      </Modal>
    );
    await userEvent.click(screen.getByRole('button'));
    expect(onClose).toHaveBeenCalledOnce();
  });

  it('calls onClose when Escape key is pressed', async () => {
    const onClose = vi.fn();
    render(
      <Modal isOpen onClose={onClose}>
        <span>x</span>
      </Modal>
    );
    await userEvent.keyboard('{Escape}');
    expect(onClose).toHaveBeenCalledOnce();
  });

  it('calls onClose when backdrop is clicked', async () => {
    const onClose = vi.fn();
    const { container } = render(
      <Modal isOpen onClose={onClose}>
        <span>x</span>
      </Modal>
    );
    const backdrop = container.querySelector('.fixed.inset-0.bg-black\\/60') as HTMLElement;
    await userEvent.click(backdrop);
    expect(onClose).toHaveBeenCalledOnce();
  });

  it('locks body scroll when open and restores on close', async () => {
    const { rerender } = render(
      <Modal isOpen onClose={vi.fn()}>
        <span>x</span>
      </Modal>
    );
    expect(document.body.style.overflow).toBe('hidden');
    rerender(
      <Modal isOpen={false} onClose={vi.fn()}>
        <span>x</span>
      </Modal>
    );
    await waitFor(() => {
      expect(document.body.style.overflow).not.toBe('hidden');
    });
  });

  it('hides close button when showCloseButton=false', () => {
    render(
      <Modal isOpen onClose={vi.fn()} showCloseButton={false}>
        <span>x</span>
      </Modal>
    );
    expect(screen.queryByRole('button')).toBeNull();
  });

  it('renders the title with font-semibold, never font-bold', () => {
    render(
      <Modal isOpen onClose={vi.fn()} title="Confirm deletion">
        <span>x</span>
      </Modal>
    );
    const title = screen.getByText('Confirm deletion');
    expect(title.className).toContain('font-semibold');
    expect(title.className).not.toContain('font-bold');
  });

  // The backdrop and panel each need an explicit transition, not framer's
  // untimed default — a real-time animation's inline style isn't a value jsdom
  // can read reliably at an arbitrary tick, so this checks the wiring by
  // source the same way RecoveryPhraseDisplay.honesty.test.ts checks a copy
  // invariant: read the component's own source rather than race the animation.
  it('wires the backdrop to TIMING and the panel to SPRING', () => {
    const here = dirname(fileURLToPath(import.meta.url));
    const src = readFileSync(join(here, 'Modal.tsx'), 'utf8');

    const motionImport = src.match(/import\s*\{([^}]*)\}\s*from\s*['"]\.\.\/motion['"]/);
    expect(motionImport).not.toBeNull();
    expect(motionImport![1]).toMatch(/\bSPRING\b/);
    expect(motionImport![1]).toMatch(/\bTIMING\b/);

    expect(src).toMatch(/transition=\{TIMING\}/);
    expect(src).toMatch(/transition=\{SPRING\}/);
  });
  it('forwards aria-describedby onto the dialog element', () => {
    render(
      <Modal isOpen onClose={vi.fn()} title="Delete site" aria-describedby="del-desc">
        <p id="del-desc">This cannot be undone.</p>
      </Modal>
    );
    expect(screen.getByRole('dialog')).toHaveAttribute('aria-describedby', 'del-desc');
  });

});
