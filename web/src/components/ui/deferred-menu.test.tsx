import { createRef, type FocusEvent as ReactFocusEvent } from 'react'
import { act, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'
import { DeferredMenu } from './deferred-menu'
import { DeferredTooltip } from './deferred-tooltip'
import { FlowTooltip, TOOLTIP_DELAY, TooltipProvider } from './tooltip'

afterEach(() => vi.useRealTimers())

it('keeps the first focus target, related target, native event and cancellation in Strict Mode', () => {
  const ref = createRef<HTMLButtonElement>()
  const focus = vi.fn()
  render(<><button>Before</button><DeferredTooltip label="Help">
    <button ref={ref} onFocus={event => {
      event.preventDefault()
      focus(event.currentTarget, event.relatedTarget, event.nativeEvent, event.isTrusted, event.defaultPrevented)
    }}>Action</button>
  </DeferredTooltip></>, { reactStrictMode: true })
  const before = screen.getByText('Before'), button = screen.getByText('Action')
  expect(ref.current).toBe(button)
  const native = new FocusEvent('focusin', { bubbles: true, relatedTarget: before })
  fireEvent(button, native)
  expect(focus).toHaveBeenCalledExactlyOnceWith(button, before, native, native.isTrusted, true)
  expect(ref.current).toBe(button)
  expect(screen.queryByRole('tooltip')).toBeNull()
})

it('lets the child handle focus before its parent and clears the persisted current target', () => {
  const order: string[] = []
  let saved: ReactFocusEvent<HTMLButtonElement> | undefined
  render(<div onFocus={() => order.push('parent')}>
    <DeferredTooltip label="Help"><button onFocus={event => {
      event.persist()
      saved = event
      order.push('child')
    }}>Action</button></DeferredTooltip>
  </div>)
  act(() => screen.getByRole('button').focus())
  expect.soft(order).toEqual(['child', 'parent'])
  expect(saved?.currentTarget).toBeNull()
})

it('delivers both trigger handlers when focus moves again before binding', () => {
  const events: string[] = []
  render(<><DeferredTooltip label="Help">
    <button onFocus={() => events.push('focus')} onBlur={() => events.push('blur')}>First</button>
  </DeferredTooltip><button>Next</button></>)
  act(() => { screen.getByText('First').focus(); screen.getByText('Next').focus() })
  expect(screen.queryByRole('tooltip')).toBeNull()
  expect(events).toEqual(['focus', 'blur'])
})

it('keeps the first capture handlers and respects their cancellation', () => {
  const capture = vi.fn(), click = vi.fn()
  render(<DeferredTooltip label="Help"><button onClickCapture={event => {
    capture()
    event.stopPropagation()
  }} onClick={click}>Action</button></DeferredTooltip>)
  fireEvent.click(screen.getByRole('button'), { detail: 0 })
  expect([capture.mock.calls.length, click.mock.calls.length]).toEqual([1, 0])
})

it('delivers one enter and one move to the trigger on first hover', () => {
  const events: string[] = []
  render(<DeferredTooltip label="Help"><button
    onPointerEnter={() => events.push('enter')}
    onPointerMove={event => events.push(event.type)}>Action</button></DeferredTooltip>)
  const button = screen.getByRole('button')
  fireEvent.pointerOver(button, { pointerType: 'mouse' })
  fireEvent.pointerMove(button, { pointerType: 'mouse' })
  expect(events).toEqual(['enter', 'pointermove'])
})

it('uses the surrounding surface for a hint opened by the first Tab', async () => {
  render(<div data-tooltip-raised=""><DeferredTooltip label="Help"><button>Action</button></DeferredTooltip></div>)
  await userEvent.tab()
  expect(screen.getByRole('tooltip')).toHaveClass('flow-tooltip-content--raised')
})

it.each(['mouse', 'pen', 'touch'])('starts the first %s hint delay once in Strict Mode', pointerType => {
  vi.useFakeTimers()
  render(<DeferredTooltip label="Help"><button>Action</button></DeferredTooltip>, { reactStrictMode: true })
  const button = screen.getByRole('button')
  fireEvent.pointerOver(button, { pointerType })
  act(() => vi.advanceTimersByTime(TOOLTIP_DELAY - 1))
  expect(screen.queryByRole('tooltip')).toBeNull()
  act(() => vi.advanceTimersByTime(1))
  if (pointerType === 'touch') expect(screen.queryByRole('tooltip')).toBeNull()
  else expect(screen.getByRole('tooltip')).toHaveTextContent('Help')
})

it('shows the keyboard hint after a cancelled first touch', async () => {
  render(<DeferredTooltip label="Help"><button>Action</button></DeferredTooltip>)
  const button = screen.getByRole('button')
  fireEvent.pointerDown(button, { pointerType: 'touch' })
  fireEvent.pointerCancel(button, { pointerType: 'touch' })
  await userEvent.tab()
  expect(button).toHaveFocus()
  expect(screen.queryByRole('tooltip')).toHaveTextContent('Help')
})

it('keeps only the second hint across rapid focus, then handles Escape and reverse Tab', async () => {
  const user = userEvent.setup()
  render(<TooltipProvider>
    <DeferredTooltip label="One"><button>First</button></DeferredTooltip>
    <DeferredTooltip label="Two"><button>Second</button></DeferredTooltip>
  </TooltipProvider>, { reactStrictMode: true })
  const first = screen.getByText('First'), second = screen.getByText('Second')
  act(() => { first.focus(); second.focus() })
  expect(screen.getByRole('tooltip')).toHaveTextContent('Two')
  expect(second).toHaveAttribute('aria-describedby', screen.getByRole('tooltip').id)
  await user.keyboard('{Escape}')
  expect(second).toHaveFocus()
  expect(screen.queryByRole('tooltip')).toBeNull()
  await user.tab({ shift: true })
  expect(first).toHaveFocus()
  expect(screen.getByRole('tooltip')).toHaveTextContent('One')
})

it('clears pending focus and the trigger ref when the focused control leaves', () => {
  const ref = createRef<HTMLButtonElement>()
  const view = render(<DeferredTooltip label="Help"><button ref={ref}>Action</button></DeferredTooltip>,
    { reactStrictMode: true })
  act(() => { ref.current!.focus(); view.unmount() })
  expect(ref.current).toBeNull()
  expect(screen.queryByRole('tooltip')).toBeNull()
})

it('does not show a delayed hint after the pointer has moved to a second control', () => {
  vi.useFakeTimers()
  render(<TooltipProvider>
    <DeferredTooltip label="One"><button>First</button></DeferredTooltip>
    <DeferredTooltip label="Two"><button>Second</button></DeferredTooltip>
  </TooltipProvider>, { reactStrictMode: true })
  const first = screen.getByText('First'), second = screen.getByText('Second')
  fireEvent.pointerOver(first, { pointerType: 'mouse' })
  act(() => vi.advanceTimersByTime(TOOLTIP_DELAY - 1))
  fireEvent.pointerOut(first, { pointerType: 'mouse', relatedTarget: second })
  fireEvent.pointerMove(second, { pointerType: 'mouse' })
  act(() => vi.advanceTimersByTime(1))
  expect(screen.queryByRole('tooltip')).toBeNull()
  act(() => vi.advanceTimersByTime(TOOLTIP_DELAY - 1))
  expect(screen.getByRole('tooltip')).toHaveTextContent('Two')
})

it.each(['Tab', 'Enter', ' ', 'ArrowDown', 'ArrowUp', 'ArrowLeft', 'ArrowRight', 'F10', 'ContextMenu'])(
  'delivers the first %s key to the trigger once with its modifiers', key => {
    const handle = vi.fn()
    render(<DeferredTooltip label="Help"><button onKeyDown={event => {
      handle(event.currentTarget, event.key, event.shiftKey)
      event.preventDefault()
    }}>Action</button></DeferredTooltip>, { reactStrictMode: true })
    const trigger = screen.getByRole('button')
    const shiftKey = key === 'Tab' || key === 'F10'
    expect(fireEvent.keyDown(trigger, { key, shiftKey })).toBe(false)
    expect(handle).toHaveBeenCalledExactlyOnceWith(trigger, key, shiftKey)
  },
)

it.each(['click', 'contextMenu', 'keyDown', 'pointerDown', 'pointerMove'] as const)(
  'keeps the first %s capture when binding a menu', input => {
    const capture = vi.fn(), bubble = vi.fn()
    const trigger = <button onClickCapture={capture} onContextMenuCapture={capture} onKeyDownCapture={capture}
      onPointerDownCapture={capture} onPointerMoveCapture={capture}
      onClick={bubble} onContextMenu={bubble} onKeyDown={bubble} onPointerDown={bubble} onPointerMove={bubble}>Open</button>
    render(<DeferredMenu trigger={trigger}>{slot => <FlowTooltip label="Help">{slot}</FlowTooltip>}</DeferredMenu>)
    fireEvent[input](screen.getByRole('button'))
    expect(capture).toHaveBeenCalledOnce()
    expect(bubble).toHaveBeenCalledOnce()
    expect(capture).toHaveBeenCalledBefore(bubble)
  },
)
