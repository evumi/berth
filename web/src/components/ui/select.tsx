import * as React from 'react'
import { Select as SelectPrimitive } from 'radix-ui'
import { Check, ChevronDown, ChevronUp } from 'lucide-react'
import { cn } from '@/lib/utils'

export type SelectProps = React.SelectHTMLAttributes<HTMLSelectElement> & {
  inputSize?: 'sm' | 'md' | 'lg'
  /** `chip`: a compact pill for page context (the environment), sized to its value. */
  appearance?: 'field' | 'chip'
  /** Shown before the value inside the trigger, e.g. a status dot. */
  leading?: React.ReactNode
}

type Option = { value: string; label: string; disabled: boolean; hidden: boolean; selected?: boolean }
type Group = { label: string; options: Option[] }

function optionText(children: React.ReactNode): string {
  return React.Children.toArray(children).map(child => React.isValidElement<{ children?: React.ReactNode }>(child)
    ? optionText(child.props.children) : String(child)).join('')
}

function readOptions(children: React.ReactNode, disabled = false): (Option | Group)[] {
  return React.Children.toArray(children).flatMap((child): (Option | Group)[] => {
    if (!React.isValidElement<React.OptionHTMLAttributes<HTMLOptionElement> & { children?: React.ReactNode }>(child)) return []
    if (child.type === React.Fragment) return readOptions(child.props.children, disabled)
    if (child.type === 'optgroup') return [{ label: child.props.label ?? '', options: readOptions(child.props.children, disabled || !!child.props.disabled).flatMap(item => 'options' in item ? item.options : [item]) }]
    if (child.type !== 'option') return []
    const text = optionText(child.props.children)
    return [{ value: String(child.props.value ?? text), label: child.props.label ?? text, disabled: disabled || !!child.props.disabled, hidden: !!child.props.hidden, selected: child.props.selected }]
  })
}

/** The shell of a field that opens a popup (select, date picker): the input's border, focus ring and states. */
export const triggerBase = 'w-full min-w-0 rounded-sm border border-input bg-surface-medium text-base text-title transition-[border-color] duration-100 ease-out enabled:hover:border-input-hover focus-visible:border-focus focus-visible:outline-none focus-visible:shadow-[0_0_0_2px_var(--bg),0_0_0_4px_var(--focus)] disabled:cursor-default disabled:border-border-light disabled:bg-fill-weak disabled:text-disabled aria-invalid:border-danger aria-invalid:hover:border-danger aria-invalid:focus-visible:border-danger'

/** Keeps the native option/event API; Radix owns single-select keyboard and popup behavior. */
export const NativeSelect = React.forwardRef<HTMLSelectElement, SelectProps>(function NativeSelect(props, ref) {
  // Radix Select has no multiple-selection or always-open listbox contract.
  if (props.multiple || (props.size ?? 0) > 1) {
    const { className, inputSize: _inputSize, appearance: _appearance, leading: _leading, ...nativeProps } = props
    return <div className={cn('relative min-w-0', className)}><select {...nativeProps} ref={ref} data-select-trigger="" className={cn(triggerBase, 'p-3')} /></div>
  }
  return <SingleSelect {...props} ref={ref} />
})

const SingleSelect = React.forwardRef<HTMLSelectElement, SelectProps>(function SingleSelect({
  className, children, inputSize = 'lg', appearance = 'field', leading, value, defaultValue, onChange, name, required, disabled,
  form, autoComplete, onInvalid, onFocus, onBlur, multiple: _multiple, size: _size, ...props
}, forwardedRef) {
  const items = readOptions(children)
  const options = items.flatMap(item => 'options' in item ? item.options : [item])
  const firstValue = options.find(option => !option.disabled)?.value ?? ''
  const initialValue = String(defaultValue ?? options.find(option => option.selected)?.value ?? firstValue)
  const [uncontrolledValue, setUncontrolledValue] = React.useState(initialValue)
  const requestedValue = value === undefined ? uncontrolledValue : String(value)
  const selected = options.find(option => option.value === requestedValue) ?? options.find(option => !option.disabled)
  const selectedValue = selected?.value ?? ''
  const nativeRef = React.useRef<HTMLSelectElement>(null)
  const triggerRef = React.useRef<HTMLButtonElement>(null)
  const setNativeRef = React.useCallback((node: HTMLSelectElement | null) => {
    nativeRef.current = node
    if (typeof forwardedRef === 'function') forwardedRef(node)
    else if (forwardedRef) forwardedRef.current = node
  }, [forwardedRef])

  const resetting = React.useRef(false)
  React.useEffect(() => {
    const owner = nativeRef.current?.form
    if (!owner) return
    const reset = () => {
      // The provider also listens for reset; only the native API should reset our state.
      resetting.current = true
      window.setTimeout(() => {
        resetting.current = false
        if (value === undefined) setUncontrolledValue(initialValue)
        else if (nativeRef.current) nativeRef.current.value = selectedValue
      }, 0)
    }
    owner.addEventListener('reset', reset, true)
    return () => owner.removeEventListener('reset', reset, true)
  }, [form, initialValue, value, selectedValue])

  function choose(next: string) {
    const select = nativeRef.current
    if (!select || resetting.current) return
    // Dispatch from the real form control so target/currentTarget, bubbling and refs stay native.
    const setter = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value')?.set
    setter?.call(select, next.slice('option:'.length))
    select.dispatchEvent(new Event('change', { bubbles: true }))
  }

  function renderOption(option: Option, index: number) {
    if (option.hidden) return null
    return <SelectPrimitive.Item key={`${option.value}-${index}`} value={`option:${option.value}`} data-value={option.value} disabled={option.disabled}
      className="relative my-0.5 flex min-h-9 cursor-default select-none items-center gap-2 rounded-sm py-2 pl-2 pr-9 text-base text-title outline-none focus-visible:shadow-none data-[state=checked]:bg-fill-weak data-[highlighted]:bg-fill-weak data-[state=checked]:data-[highlighted]:bg-fill data-[disabled]:pointer-events-none data-[disabled]:text-disabled">
      <SelectPrimitive.ItemText className="min-w-0 [overflow-wrap:anywhere]">{option.label}</SelectPrimitive.ItemText>
      <SelectPrimitive.ItemIndicator className="absolute right-2 flex size-5 items-center justify-center"><Check aria-hidden className="size-4" strokeWidth={1.8} /></SelectPrimitive.ItemIndicator>
    </SelectPrimitive.Item>
  }

  return <div className={cn('relative min-w-0', className)}>
    <select ref={setNativeRef} aria-hidden="true" tabIndex={-1} className="sr-only" data-select-native=""
      name={name} required={required} disabled={disabled} form={form} autoComplete={autoComplete} value={selectedValue}
      onFocus={() => triggerRef.current?.focus()}
      onInvalid={event => { triggerRef.current?.focus(); onInvalid?.(event) }}
      onChange={event => { if (value === undefined) setUncontrolledValue(event.target.value); onChange?.(event) }}>
      {children}
    </select>
    {/* Supply our own native bridge: the stock Root would add a second select with encoded values. */}
    <SelectPrimitive.unstable_Provider value={`option:${selectedValue}`} onValueChange={choose} disabled={disabled}>
      <SelectPrimitive.Trigger {...props as React.ComponentPropsWithoutRef<typeof SelectPrimitive.Trigger>}
        ref={triggerRef} data-select-trigger="" data-value={selectedValue} aria-required={required || undefined} title={props.title ?? selected?.label}
        onFocus={onFocus as unknown as React.FocusEventHandler<HTMLButtonElement>}
        onBlur={onBlur as unknown as React.FocusEventHandler<HTMLButtonElement>}
        className={cn(triggerBase, 'group flex items-center justify-between gap-2 px-3 text-left data-[state=open]:border-focus aria-invalid:data-[state=open]:border-danger', inputSize === 'sm' ? 'h-8' : inputSize === 'md' ? 'h-9' : 'h-10',
          appearance === 'chip' && 'h-8 w-auto max-w-full gap-1.5 rounded-full border-border-light bg-surface pl-3 pr-2.5 text-sm font-medium shadow-xs enabled:hover:border-border enabled:hover:bg-fill-weak data-[state=open]:border-border data-[state=open]:bg-fill-weak')}>
        {leading && <span aria-hidden className="flex shrink-0 items-center gap-1.5">{leading}</span>}
        {/* Radix Value discards className; the wrapper owns text truncation. */}
        <span className="min-w-0 flex-1 truncate"><SelectPrimitive.Value>{selected?.label ?? ' '}</SelectPrimitive.Value></span>
        <SelectPrimitive.Icon asChild><ChevronDown aria-hidden strokeWidth={1.8} className="size-4 shrink-0 text-helper transition-transform duration-200 ease-out group-data-[state=open]:rotate-180 group-disabled:text-disabled motion-reduce:transition-none" /></SelectPrimitive.Icon>
      </SelectPrimitive.Trigger>
      <SelectPrimitive.Portal>
        <SelectPrimitive.Content position="popper" sideOffset={4} collisionPadding={16}
          className="z-[60] max-h-[min(360px,var(--radix-select-content-available-height))] min-w-[var(--radix-select-trigger-width)] max-w-[calc(100vw-32px)] overflow-hidden rounded-md border border-border-light bg-surface-medium p-1 text-body shadow-popover data-[state=open]:animate-fade-in motion-reduce:animate-none">
          <SelectPrimitive.ScrollUpButton className="flex h-6 items-center justify-center text-description"><ChevronUp aria-hidden className="size-4" strokeWidth={1.8} /></SelectPrimitive.ScrollUpButton>
          <SelectPrimitive.Viewport>
            {items.map((item, index) => 'options' in item
              ? <SelectPrimitive.Group key={`group-${index}`}><SelectPrimitive.Label className="px-2 pb-0.5 pt-1.5 text-xs font-medium text-description">{item.label}</SelectPrimitive.Label>{item.options.map(renderOption)}</SelectPrimitive.Group>
              : renderOption(item, index))}
          </SelectPrimitive.Viewport>
          <SelectPrimitive.ScrollDownButton className="flex h-6 items-center justify-center text-description"><ChevronDown aria-hidden className="size-4" strokeWidth={1.8} /></SelectPrimitive.ScrollDownButton>
        </SelectPrimitive.Content>
      </SelectPrimitive.Portal>
    </SelectPrimitive.unstable_Provider>
  </div>
})
