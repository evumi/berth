import { useLang } from '.'
import { nodeChartText } from './node-charts-text'

export function useNodeChartText() {
  return nodeChartText(useLang())
}
