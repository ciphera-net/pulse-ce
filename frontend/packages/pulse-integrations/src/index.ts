export * from './integrations'
// docsUrl/DOCS_ORIGIN are part of the surface the dashboard's lib/docs.ts gave its
// consumers (pricing FAQ, the guide pages); without them the marketing app cannot
// import the guides from this package at all.
export * from './docs'
