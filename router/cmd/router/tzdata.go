package main

// Policies name time zones, and the published image has no zoneinfo of its
// own. Without this a rule written in a local zone could not be saved there.
import _ "time/tzdata"
