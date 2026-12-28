import { vi } from 'vitest'

export function simulateMenuExit(motion = 'floating') {
  // The test DOM does not run CSS animations, so report one for a closed menu.
  const read = window.getComputedStyle.bind(window)
  return vi.spyOn(window, 'getComputedStyle').mockImplementation((node, pseudo) => {
    const current = read(node, pseudo)
    return node.getAttribute('data-flow-motion') === motion ? new Proxy(current, {
      get: (target, key) => key === 'animationName' ? node.getAttribute('data-state') === 'closed' ? 'leave' : 'enter' : Reflect.get(target, key, target),
    }) : current
  })
}
