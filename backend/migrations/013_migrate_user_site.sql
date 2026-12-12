-- * Migrate specific user site to organization (Manual Fix)
UPDATE sites 
SET organization_id = 'c8be71ae-86b5-47e2-ba50-09c0240c4d95' 
WHERE user_id = 'e44185e1-1060-468c-897f-8d3176bc28c3' AND organization_id IS NULL;
