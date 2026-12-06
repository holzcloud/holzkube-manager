// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import {
  type SchematicWarning,
  WARNING_INSTALLER_IGNORES_KERNEL_ARGS,
  WARNING_INSTALLER_IGNORES_META,
} from '@/api'

/**
 * The installer/initramfs asymmetry, said out loud.
 *
 * Talos states it verbatim: *"installer and initramfs images only support
 * system extensions (kernel args and META are ignored)"*. So a schematic
 * carrying kernel arguments produces an ISO that has them and an installed
 * system that does not. The machine boots correctly from the USB stick and then
 * installs a subtly different system, and nothing anywhere reports it.
 *
 * The only moment an operator can act on that is while they are still authoring
 * the schematic, which is why this is rendered live from the form rather than
 * only from the server's answer to the create request. The warning fires while
 * authoring, not afterwards.
 *
 * The component is pure: it takes the list and renders it. That is what makes
 * "the live warning and the server's warning say the same thing" checkable --
 * both go through here, and the wording below is the server's own text
 * duplicated once, in one place, keyed by the same code constants the server
 * exports.
 */

/**
 * The detail text for a locally predicted warning.
 *
 * These are the server's own sentences, transcribed character for character
 * from `imagefactory.Warnings`, so that the warning an operator reads while
 * typing and the warning they read after submitting cannot disagree in
 * wording -- two different sentences about one condition read as two problems.
 *
 * "Cannot disagree" is enforced rather than asserted: `TestWarningDetailsMatchTheUI`
 * in `internal/imagefactory/warnings_test.go` reads this file and fails if either
 * string drifts from the constant it was copied from. The check lives on the Go
 * side because that is where the text is authored; vitest cannot read outside
 * `web/` without loosening the bundler's filesystem allowlist, which is a real
 * cost for a test-only convenience.
 */
const KERNEL_ARGS_DETAIL =
  'Kernel arguments apply to the ISO, PXE and disk images only. The installer and initramfs images honour system extensions and ignore kernel arguments, so a machine installed from this schematic boots without them. Set the same arguments in the machine configuration under .machine.install.extraKernelArgs so the installed system matches the media it was installed from.'

const META_DETAIL =
  'META values are written when the image is built and apply to the ISO, PXE and disk images only. The installer and initramfs images honour system extensions and ignore META, so these values are not reapplied when the node is installed or upgraded. Set anything that must survive an upgrade in the machine configuration, alongside .machine.install.extraKernelArgs, rather than relying on the schematic.'

/**
 * Predicts the warnings the server will return for a schematic's contents.
 *
 * The predicate is client-side on purpose -- there is no request to make while
 * somebody is still filling in a row -- and the *text* is the server's, so the
 * two surfaces cannot drift apart in wording. The predicate is the server's
 * too, stated the way the server states it: `len(ExtraKernelArgs) > 0` and
 * `len(Meta) > 0` in `internal/imagefactory/warnings.go`, the presence of an
 * entry and nothing at all about what is in it.
 *
 * It used to ask for a *non-blank* entry, which is a different question and
 * agrees with the server only for records created through this form, because
 * `submit` drops blank rows before sending. Every other record -- one created
 * through the API, or written by an earlier build -- is fed to this function
 * directly by `SchematicDetailBody`, which therefore rendered no warning for a
 * schematic the server's own `Warnings()` warns about. One schematic then shows
 * the warning on the create panel and none when it is reopened, which is worse
 * than either alone: it teaches the operator that the panel is unreliable.
 *
 * Blank rows are the live form's problem, and they are filtered where that
 * already happens -- in `LiveSchematicWarnings`, on the same terms as `submit`.
 * This function answers exactly one question, "what will the server say about
 * these contents", so there is one predicate rather than two that can disagree.
 */
export function predictWarnings(
  kernelArgs: string[],
  meta: { value: string }[],
): SchematicWarning[] {
  const warnings: SchematicWarning[] = []
  if (kernelArgs.length > 0) {
    warnings.push({
      code: WARNING_INSTALLER_IGNORES_KERNEL_ARGS,
      detail: KERNEL_ARGS_DETAIL,
    })
  }
  if (meta.length > 0) {
    warnings.push({
      code: WARNING_INSTALLER_IGNORES_META,
      detail: META_DETAIL,
    })
  }
  return warnings
}

/**
 * The heading for the schematic-authoring warnings, which is what this
 * component was written for and stays its default.
 *
 * It is a specific claim -- the ISO and the installed system will differ -- and
 * it is the right claim for the two `schematic.` codes and wrong for anything
 * else. An installer reference reached past a repository that never answered
 * says nothing about an ISO diverging from an installed system, so it is shown
 * through this component with a different heading rather than through a forked
 * copy of it. The two transcribed detail sentences above are read byte for byte
 * by TestWarningDetailsMatchTheUI on the Go side, which is the reason not to
 * fork: a second component is a second thing for that guard to miss.
 */
const DEFAULT_HEADING = 'This schematic will produce an ISO and an installed system that differ.'

/**
 * Renders a warning list. Nothing to say renders nothing at all -- an empty
 * alert box would train the operator to ignore the box.
 */
export function SchematicWarnings({
  warnings,
  heading = DEFAULT_HEADING,
  label = 'Schematic warnings',
}: {
  warnings: SchematicWarning[]
  heading?: string
  label?: string
}) {
  if (warnings.length === 0) {
    return null
  }

  return (
    <div
      role="alert"
      aria-label={label}
      className="rounded-md border border-amber-500/50 bg-amber-500/10 px-4 py-3 text-sm"
    >
      <p className="font-semibold">{heading}</p>
      <ul className="mt-2 space-y-2">
        {warnings.map((warning) => (
          <li key={warning.code}>
            <span className="font-mono text-xs text-muted-foreground">{warning.code}</span>
            <p className="mt-0.5">{warning.detail}</p>
          </li>
        ))}
      </ul>
    </div>
  )
}

/**
 * The live half: the same component, fed from the form rather than the server.
 *
 * It predicts on what `submit` would actually send rather than on what is on
 * screen, dropping blank rows exactly as `submit` does, so an empty row the
 * operator has just added does not raise a warning about a value nobody has
 * typed yet. The filtering lives here because it is a fact about this form --
 * that a row exists before it has content -- and not about the server's rule,
 * which `predictWarnings` states unchanged.
 */
export function LiveSchematicWarnings({
  kernelArgs,
  meta,
}: {
  kernelArgs: string[]
  meta: { value: string }[]
}) {
  return (
    <SchematicWarnings
      warnings={predictWarnings(
        kernelArgs.filter((arg) => arg.trim() !== ''),
        meta.filter((entry) => entry.value.trim() !== ''),
      )}
    />
  )
}
