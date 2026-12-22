package playback

// IndexDigest is indexDigest, for the checks that put a keyframe index in the
// database a plan is cut on.
var IndexDigest = indexDigest

// PlanRevision is planRevision, for the checks that store a plan of a later
// revision than this build reads.
const PlanRevision = planRevision

// DerivedPlanRevision is derivedPlanRevision, for the checks that read the plan
// a derived text track is stored in.
const DerivedPlanRevision = derivedPlanRevision
