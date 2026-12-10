// What a person sees when Pocket AI needs their Anthropic API key for the
// things this app does by itself (item guesses, the nightly review, …).
// Their own clicks keep working without one.
import type { AIKeyInfo } from '../lib/types'
import { Icon } from './icons'

function SetUp({ url }: { url?: string }) {
  if (!url) return null
  return <> <a href={url} target="_blank" rel="noreferrer">Set it up →</a></>
}

/** Next to an automatic switch: shown while Pocket AI has no API key; stronger when the switch is on. */
export function KeyNote({ info, feature, on }: { info?: AIKeyInfo; feature: string; on: boolean }) {
  if (!info?.missing) return null
  return (
    <div className={`callout ${on ? 'warn' : ''} mt-sm`}>
      <Icon name="key" size={15} />
      <span>Automatic {feature} needs an API key (Anthropic, OpenAI or Google) in Pocket AI.<SetUp url={info.setup_url} /></span>
    </div>
  )
}

/** Where the result would appear, once Pocket AI turned the app's own work away. */
export function KeyBanner({ info, feature, className = 'mb' }: { info?: AIKeyInfo; feature: string; className?: string }) {
  if (!info?.notice || !info.auto.includes(feature)) return null
  return (
    <div className={`callout warn ${className}`}>
      <Icon name="key" size={15} />
      <span>Automatic {feature} {feature.endsWith('s') ? 'are' : 'is'} paused until you add an AI API key in Pocket AI. What you start yourself still works.<SetUp url={info.setup_url || info.notice.setup_url} /></span>
    </div>
  )
}
