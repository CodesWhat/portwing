// SPDX-License-Identifier: MIT

import { type FeatureCategory, features } from "@/app/data/features";
import { inlineCode } from "@/lib/inline-code";

const GROUPS: { id: FeatureCategory; label: string }[] = [
  { id: "security", label: "Security" },
  { id: "control", label: "Control" },
  { id: "operations", label: "Operations" },
];

/** Every capability at once, grouped, each linking to its docs page. */
export function CapabilityList() {
  return (
    <div className="caps">
      {GROUPS.map((group) => (
        <div className="capg" key={group.id}>
          <h3 id={`caps-${group.id}`}>{group.label}</h3>
          <ul aria-labelledby={`caps-${group.id}`}>
            {features
              .filter((feature) => feature.category === group.id)
              .map((feature) => (
                <li key={feature.title}>
                  <h4>
                    <a href={feature.href}>{feature.title}</a>
                  </h4>
                  <p>{inlineCode(feature.description)}</p>
                </li>
              ))}
          </ul>
        </div>
      ))}
    </div>
  );
}
