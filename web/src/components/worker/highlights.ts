import { StateEffect } from '@codemirror/state'
import { Decoration, EditorView, ViewPlugin, type DecorationSet, type ViewUpdate } from '@codemirror/view'
import { loadEngine, type EngineLang } from '@/lib/highlight'
import type { Live } from '@/lib/highlight/engine'

const loaded = StateEffect.define<null>()

// Keep CodeMirror's parser and editing features; the existing Highlights Live tokenizer owns colour.
export function workerHighlights(language: EngineLang) {
  return ViewPlugin.fromClass(class {
    decorations: DecorationSet = Decoration.none
    private live?: Live
    private disposed = false

    constructor(private readonly view: EditorView) {
      void loadEngine().then((engine) => {
        if (this.disposed) return
        this.live = new engine.Live(language, view.state.doc.toString())
        view.contentDOM.dataset.highlighter = 'highlights'
        view.dispatch({ effects: loaded.of(null) })
      }).catch(() => { /* Editing works with plain text while the shared engine is unavailable. */ })
    }

    update(update: ViewUpdate) {
      if (!this.live) return
      try {
        if (update.docChanged) this.live.sync(update.state.doc.toString())
        if (update.docChanged || update.viewportChanged || update.transactions.some((transaction) => transaction.effects.some((effect) => effect.is(loaded)))) this.decorations = this.visibleTokens()
      } catch {
        this.live.dispose(); this.live = undefined; this.decorations = Decoration.none
        delete this.view.contentDOM.dataset.highlighter
      }
    }

    private visibleTokens() {
      const ranges = []
      for (const visible of this.view.visibleRanges) {
        let line = this.view.state.doc.lineAt(visible.from)
        while (line.from <= visible.to) {
          let offset = line.from
          for (const token of this.live!.line(line.number - 1)) {
            const from = Math.max(offset, visible.from)
            const to = Math.min(offset + token.text.length, visible.to)
            offset += token.text.length
            if (from >= to) continue
            const style = [token.color && `color:${token.color}`, token.italic && 'font-style:italic', token.bold && 'font-weight:600'].filter(Boolean).join(';')
            if (style) ranges.push(Decoration.mark({ attributes: { style } }).range(from, to))
          }
          if (line.number === this.view.state.doc.lines || line.to >= visible.to) break
          line = this.view.state.doc.line(line.number + 1)
        }
      }
      return Decoration.set(ranges, true)
    }

    destroy() { this.disposed = true; this.live?.dispose() }
  }, { decorations: (value) => value.decorations })
}
