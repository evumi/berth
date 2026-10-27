import { describe, expect, it } from 'vitest'
import { CENTER_CHROME, constrainPanels, MIN_DESKTOP_WIDTH, MIN_EDITOR_HEIGHT, panelDefaults, readPanelSizes } from './panel-sizes'

describe('worker panel constraints', () => {
  it('reserves a usable editor across widths without mutating saved preferences', () => {
    const preferred = { explorer: 420, debug: 600, activity: 400 }
    for (const width of [MIN_DESKTOP_WIDTH, 900, 1040, 1200, 1440]) {
      const sizes = constrainPanels(preferred, width, 800)
      expect(width - sizes.explorer - sizes.debug - 14).toBeGreaterThanOrEqual(380)
      expect(sizes.explorer).toBeGreaterThanOrEqual(168)
      expect(sizes.debug).toBeGreaterThanOrEqual(280)
      expect(sizes.explorer).toBeLessThanOrEqual(sizes.explorerMax)
      expect(sizes.debug).toBeLessThanOrEqual(sizes.debugMax)
    }
    expect(constrainPanels(preferred, 1600, 1000)).toMatchObject(preferred)
    expect(preferred).toEqual({ explorer: 420, debug: 600, activity: 400 })
  })
  it('switches to accessible single-panel navigation below the column minimum', () => {
    expect(constrainPanels(panelDefaults, MIN_DESKTOP_WIDTH - 1, 600).narrow).toBe(true)
    expect(constrainPanels(panelDefaults, MIN_DESKTOP_WIDTH, 600).narrow).toBe(false)
  })
  it('caps activity by both the 60 percent rule and usable editor space', () => {
    for (const height of [100, 240, 300, 351, 400, 600, 1000]) {
      const { activity, activityMax } = constrainPanels(panelDefaults, 1200, height)
      expect(activity).toBeGreaterThanOrEqual(0)
      expect(activity).toBeLessThanOrEqual(height * 0.6)
      expect(activity).toBeLessThanOrEqual(Math.max(0, height - CENTER_CHROME - MIN_EDITOR_HEIGHT))
      expect(activity).toBeLessThanOrEqual(activityMax)
    }
    expect(constrainPanels(panelDefaults, 1200, 300).activity).toBeLessThan(120)
  })
})

describe('worker panel storage', () => {
  it.each([null, '', '{', 'null', '[]', '{"version":2,"explorer":300}', '{"version":1,"explorer":"300","debug":-5,"activity":1e999}'])('recovers invalid storage %s', (raw) => {
    expect(readPanelSizes(raw)).toEqual(panelDefaults)
  })
  it('restores valid preferences and rejects individual out-of-range dimensions', () => {
    expect(readPanelSizes('{"version":1,"explorer":300,"debug":900,"activity":350}')).toEqual({ explorer: 300, debug: 360, activity: 350 })
  })
})
