import { expect, it } from 'vitest'
import { EditorState, type Transaction } from '@codemirror/state'
import { history, isolateHistory, redo, undo } from '@codemirror/commands'
import { setSourceProvenance, sourceProvenanceField, sourceProvenanceHistory } from './editor'

for (const restoredText of ['displayed\n', 'historical\n']) {
  it(`undo/redo restores provenance with ${restoredText === 'displayed\n' ? 'identical' : 'changed'} text`, () => {
    const initial = { raw: 'raw', displayed: 'displayed\n' }
    const restored = { raw: restoredText, displayed: restoredText }
    let state = EditorState.create({ doc: initial.displayed, extensions: [history(), sourceProvenanceField.init(() => initial), sourceProvenanceHistory] })
    const target = () => ({ state, dispatch: (transaction: Transaction) => { state = transaction.state } })
    state = state.update({
      changes: restoredText === initial.displayed ? undefined : { from: 0, to: state.doc.length, insert: restoredText },
      effects: setSourceProvenance.of(restored), annotations: isolateHistory.of('full'),
    }).state
    state = state.update({ changes: { from: state.doc.length, insert: '// edit' } }).state
    expect(undo(target())).toBe(true)
    expect(state.doc.toString()).toBe(restoredText)
    expect(state.field(sourceProvenanceField)).toBe(restored)
    expect(undo(target())).toBe(true)
    expect(state.doc.toString()).toBe(initial.displayed)
    expect(state.field(sourceProvenanceField)).toBe(initial)
    expect(redo(target())).toBe(true)
    expect(state.doc.toString()).toBe(restoredText)
    expect(state.field(sourceProvenanceField)).toBe(restored)
    expect(redo(target())).toBe(true)
    expect(state.doc.toString()).toBe(restoredText + '// edit')
    expect(state.field(sourceProvenanceField)).toBe(restored)
  })
}
