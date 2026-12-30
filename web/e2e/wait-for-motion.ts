import type { Locator } from '@playwright/test'

// Only the surface moves into place. Its children may animate indefinitely.
export async function waitForEntrance(surface: Locator) {
  await surface.evaluate(async element => {
    await Promise.all(element.getAnimations().map(animation => animation.finished))
  })
}
