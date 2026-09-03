// The pixel budget is bounded on both sides in CUE, which is the one place the
// bound can be stated without a parse. Below is refused because a budget under a
// 64x64 picture admits nothing and would read as "previews are broken" rather
// than as a configuration error; above is refused because a ceiling larger than
// any AVC level is not a ceiling.
preview: maxPixels: 1024
